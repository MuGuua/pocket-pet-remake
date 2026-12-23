package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"pocket-pet-remake/server/internal/config"
	"pocket-pet-remake/server/internal/data/provider"
	"pocket-pet-remake/server/internal/module/admin"
	"pocket-pet-remake/server/internal/module/auth"
	"pocket-pet-remake/server/internal/module/bag"
	"pocket-pet-remake/server/internal/module/battle"
	"pocket-pet-remake/server/internal/module/equipment"
	"pocket-pet-remake/server/internal/module/item"
	"pocket-pet-remake/server/internal/module/monster"
	"pocket-pet-remake/server/internal/module/npc"
	"pocket-pet-remake/server/internal/module/npcdialogue"
	"pocket-pet-remake/server/internal/module/pet"
	"pocket-pet-remake/server/internal/module/petprogression"
	"pocket-pet-remake/server/internal/module/player"
	"pocket-pet-remake/server/internal/module/playerskill"
	"pocket-pet-remake/server/internal/module/progression"
	"pocket-pet-remake/server/internal/module/quest"
	"pocket-pet-remake/server/internal/module/runtimeview"
	"pocket-pet-remake/server/internal/module/session"
	"pocket-pet-remake/server/internal/module/skill"
	"pocket-pet-remake/server/internal/module/storyprogress"
	"pocket-pet-remake/server/internal/module/unlock"
	"pocket-pet-remake/server/internal/module/wallet"
	"pocket-pet-remake/server/internal/module/world"
	httptransport "pocket-pet-remake/server/internal/transport/http"
	wstransport "pocket-pet-remake/server/internal/transport/ws"
)

const (
	movementLifecyclePersistenceTimeout = 3 * time.Second
	movementShutdownDrainTimeout        = 5 * time.Second
)

// App is the main application struct.
// It holds the HTTP server, session service, logger, and cleanup closers.
type App struct {
	server                    *http.Server
	sessionService            *session.Service
	battleHandler             *wstransport.BattleHandler
	wsHub                     *wstransport.Hub
	movementPersistenceWorker *movementPersistenceWorker
	worldHandler              *wstransport.WorldHandler
	logger                    *log.Logger
	cleanupClosers            []io.Closer
}

// 每个启动任务只写入自己的缓存。日志仅记录固定阶段名与耗时。
type startupTask struct {
	name string
	load func(context.Context) error
}

// 限制同时读取的数量，避免冷启动时一次占满数据库连接池。
// 总预算覆盖慢速远程连接，任一必需任务失败即取消其余查询并等待它们退出。
func warmRuntimeCaches(logger *log.Logger, tasks []startupTask) error {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	slots := make(chan struct{}, 3)
	var workers sync.WaitGroup
	var first sync.Once
	var failure error
	for _, task := range tasks {
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() { <-slots }()
			started := time.Now()
			logger.Printf("[startup] begin stage=%s", task.name)
			// 首次尝试单独限时。只重试超时的只读任务，业务校验失败应立即退出。
			attempt, stop := context.WithTimeout(ctx, 45*time.Second)
			err := task.load(attempt)
			timedOut := errors.Is(attempt.Err(), context.DeadlineExceeded)
			stop()
			if err != nil && timedOut && ctx.Err() == nil {
				logger.Printf("[startup] retry stage=%s after timeout", task.name)
				err = task.load(ctx)
			}
			logger.Printf("[startup] end stage=%s elapsed_ms=%d success=%t", task.name, time.Since(started).Milliseconds(), err == nil)
			if err != nil {
				first.Do(func() {
					failure = fmt.Errorf("startup stage %s: %w", task.name, err)
					cancel()
				})
			}
		}()
	}
	workers.Wait()
	if failure != nil {
		return failure
	}
	return ctx.Err()
}

func New(cfg config.Config, logger *log.Logger) (*App, error) {
	started := time.Now()
	logger.Print("[startup] connecting to PostgreSQL and Redis")
	deps, closers, err := provider.OpenDependencies(cfg)
	if err != nil {
		return nil, err
	}
	logger.Printf("[startup] dependencies ready elapsed_ms=%d", time.Since(started).Milliseconds())
	application, err := newApp(cfg, logger, deps, closers)
	if err != nil {
		// 缓存加载失败时尚未进入运行循环，需要在这里释放连接池。
		for _, closer := range closers {
			_ = closer.Close()
		}
		return nil, err
	}
	logger.Printf("[startup] initialization complete elapsed_ms=%d", time.Since(started).Milliseconds())
	return application, nil
}

func NewWithDependencies(cfg config.Config, logger *log.Logger, deps provider.Dependencies) (*App, error) {
	return newApp(cfg, logger, deps, nil)
}

func newApp(cfg config.Config, logger *log.Logger, deps provider.Dependencies, closers []io.Closer) (*App, error) {
	repos, err := provider.NewConfiguredBundle(cfg, deps)
	if err != nil {
		return nil, err
	}

	signer := auth.NewHMACSigner(cfg.JWTSecret, cfg.AccessTokenTTL)
	adminSigner := admin.NewHMACSigner(cfg.JWTSecret, cfg.AccessTokenTTL)
	authService := auth.NewService(repos.Accounts, repos.WSTokens, signer, cfg.WSTokenTTL)
	adminService := admin.NewService(repos.Admins, adminSigner)
	// 后台审计日志与管理员账号共用 AdminRepository；仓储实现了写日志接口时才装配，避免影响测试桩。
	if logWriter, ok := repos.Admins.(admin.OperationLogWriter); ok {
		adminService.SetOperationLogWriter(logWriter)
	}
	bagService := bag.NewService(repos.Bags)
	itemService := item.NewService(repos.Items)
	skillService := skill.NewService(repos.Skills)
	progressionService := progression.NewService(repos.Progression)
	equipmentService := equipment.NewService(repos.Equipment, progressionService, repos.Players, repos.Pets, skillService)
	petProgressionService := petprogression.NewService(repos.PetProgression)
	playerService := player.NewService(repos.Players, skillService, progressionService, equipmentService)
	playerSkillService := playerskill.NewService(repos.PlayerSkills)
	petService := pet.NewService(repos.Pets, skillService, repos.Monsters, petProgressionService)
	var playerSnapshotRefresher runtimeview.PlayerCombatSnapshotRefresher
	if refresher, ok := repos.Players.(runtimeview.PlayerCombatSnapshotRefresher); ok {
		playerSnapshotRefresher = refresher
	}
	var petSnapshotRefresher runtimeview.PetCombatSnapshotRefresher
	if refresher, ok := repos.Pets.(runtimeview.PetCombatSnapshotRefresher); ok {
		petSnapshotRefresher = refresher
	}
	var equipmentSnapshotRefresher runtimeview.EquipmentSnapshotRefresher
	if refresher, ok := repos.Equipment.(runtimeview.EquipmentSnapshotRefresher); ok {
		equipmentSnapshotRefresher = refresher
	}
	var skillSnapshotRefresher runtimeview.SkillProgressSnapshotRefresher
	if refresher, ok := repos.PlayerSkills.(runtimeview.SkillProgressSnapshotRefresher); ok {
		skillSnapshotRefresher = refresher
	}
	runtimeSnapshotService := runtimeview.NewService(
		playerSnapshotRefresher,
		petSnapshotRefresher,
		equipmentSnapshotRefresher,
		skillSnapshotRefresher,
	)
	questService := quest.NewService(repos.Quests)
	storyProgressService := storyprogress.NewService(repos.StoryProgress)
	unlockService := unlock.NewService(repos.Unlocks)
	npcService := npc.NewService(repos.NPCs)
	npcDialogueService := npcdialogue.NewService(repos.NPCDialogues, &npcdialogue.QuestServiceAdapter{Service: questService})
	walletService := wallet.NewService(repos.Wallets)
	worldService := world.NewService(repos.World)
	worldService.SetMovementStateRepository(repos.MovementStates)
	movementWorker, err := newMovementPersistenceWorker(
		worldService,
		playerService,
		logger,
		cfg.MovementPersistenceInterval,
		cfg.MovementPersistenceBatchSize,
	)
	if err != nil {
		return nil, fmt.Errorf("create movement persistence worker: %w", err)
	}
	monsterService := monster.NewService(repos.Monsters, skillService, petService)
	battleService := battle.NewService(monsterService)
	// 各项只读取自己的配置，全部成功后才发布战斗解析器和对外监听。
	if err := warmRuntimeCaches(logger, []startupTask{
		{"skills", skillService.RefreshRuntimeCache},
		{"player_progression", progressionService.RefreshRuntimeCache},
		{"pet_progression", petProgressionService.RefreshRuntimeCache},
		{"movement", worldService.RefreshMovementConfig},
		{"world_aoi", worldService.RefreshAOIConfig},
		{"scene_boundaries", worldService.RefreshSceneBoundaryCache},
		{"navigation", worldService.RefreshSceneNavigationCache},
		{"rewards", monsterService.RefreshBattleRewardCache},
		{"battle_cursor", func(ctx context.Context) error { return battleService.EnsureNextBattleID(ctx, repos.Battles) }},
	}); err != nil {
		return nil, err
	}
	battle.SetRuntimeSkillResolver(skillService.BattleResolver())
	equipmentService.SetBattleChecker(battleService)
	playerService.SetBattleChecker(battleService)
	battle.SetPetSkinResolver(petService.ResolveSkinID)
	sessionService := session.NewService(logger, cfg.HeartbeatInterval, cfg.HeartbeatTimeout)

	authHandler := wstransport.NewAuthHandler(authService, sessionService)
	worldHandler := wstransport.NewWorldHandler(sessionService, playerService, petService, questService, walletService, worldService, monsterService, equipmentService)
	if err := worldHandler.ConfigureWorldRelay(repos.WorldEvents); err != nil {
		return nil, err
	}
	petHandler := wstransport.NewPetHandler(sessionService, petService, petProgressionService)
	playerHandler := wstransport.NewPlayerHandler(sessionService, playerService)
	equipmentHandler := wstransport.NewEquipmentHandler(sessionService, equipmentService)
	battleHandler := wstransport.NewBattleHandler(sessionService, playerService, petService, bagService, walletService, worldService, questService, npcService, npcDialogueService, battleService, repos.Battles, equipmentService, playerSkillService, itemService)
	worldHandler.SetRuntimeSnapshotService(runtimeSnapshotService)
	worldHandler.SetStoryProgressService(storyProgressService)
	worldHandler.SetMovementFinalPersister(movementWorker)
	equipmentHandler.SetRuntimeSnapshotService(runtimeSnapshotService)
	equipmentHandler.SetBagService(bagService)
	battleHandler.SetRuntimeSnapshotService(runtimeSnapshotService)
	battleHandler.SetMovementFinalPersister(movementWorker)
	bagHandler := wstransport.NewBagHandler(sessionService, bagService, itemService, walletService, playerService, petService, equipmentService, worldService, npcService)
	persistFinalMovement := func(playerID uint64) {
		persistCtx, cancel := context.WithTimeout(context.Background(), movementLifecyclePersistenceTimeout)
		defer cancel()
		if err := movementWorker.PersistPlayerMovement(persistCtx, playerID); err != nil {
			logger.Printf("persist lifecycle movement failed player_id=%d: %v", playerID, err)
		}
	}
	// 最终位置必须先于战斗托管结算和世界离场广播写回，避免后续流程读取旧永久坐标。
	sessionService.SetDisconnectHandler(persistFinalMovement)
	sessionService.SetReplacementHandler(persistFinalMovement)
	sessionService.AddDisconnectHandler(battleHandler.HandleSessionDisconnect)
	sessionService.AddDisconnectHandler(worldHandler.HandleOfflineSession)
	questHandler := wstransport.NewQuestHandler(questService, sessionService, bagService, petService, walletService, unlockService, playerService)
	wsRouter := wstransport.NewRouter(authHandler, worldHandler, petHandler, playerHandler, equipmentHandler, battleHandler, bagHandler, questHandler, sessionService)
	wsHub := wstransport.NewHub(logger, wsRouter, sessionService)
	loginHandler := httptransport.NewLoginHandler(authService)
	registerHandler := httptransport.NewRegisterHandler(playerService)
	adminHandlers := httptransport.NewAdminHandlers(adminService, authService, sessionService, playerService, petService, bagService, itemService, equipmentService, skillService, monsterService, questService, npcService, npcDialogueService, walletService, unlockService, progressionService, petProgressionService, worldService)
	httpHandler := buildHTTPHandler(loginHandler, registerHandler, adminHandlers, wsHub)

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           httpHandler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	return &App{
		worldHandler:              worldHandler,
		server:                    server,
		sessionService:            sessionService,
		battleHandler:             battleHandler,
		wsHub:                     wsHub,
		movementPersistenceWorker: movementWorker,
		logger:                    logger,
		cleanupClosers:            closers,
	}, nil
}

func (a *App) Run(ctx context.Context) error {
	defer a.closeResources()
	relayCtx, stopRelay := context.WithCancel(ctx)
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		if a.worldHandler != nil {
			a.worldHandler.RunWorldRelay(relayCtx)
		}
	}()
	defer func() { stopRelay(); <-relayDone }()
	movementWorkerCtx, stopMovementWorker := context.WithCancel(ctx)
	movementWorkerDone := make(chan struct{})
	if a.movementPersistenceWorker == nil {
		close(movementWorkerDone)
	} else {
		go func() {
			defer close(movementWorkerDone)
			a.movementPersistenceWorker.Run(movementWorkerCtx)
		}()
	}
	// worker 必须先停止，随后在有限时间内排空 dirty 集合，最后才关闭 Redis 与 PostgreSQL 连接。
	defer func() {
		stopMovementWorker()
		<-movementWorkerDone
		if a.movementPersistenceWorker == nil {
			return
		}
		drainCtx, cancel := context.WithTimeout(context.Background(), movementShutdownDrainTimeout)
		defer cancel()
		result, err := a.movementPersistenceWorker.DrainDirtyMovement(drainCtx)
		if err != nil {
			a.logger.Printf(
				"movement persistence shutdown drain failed: claimed=%d persisted=%d stale=%d requeued=%d: %v",
				result.Claimed, result.Persisted, result.Stale, result.Requeued, err,
			)
			return
		}
		a.logger.Printf(
			"movement persistence shutdown drain completed: claimed=%d persisted=%d stale=%d requeued=%d",
			result.Claimed, result.Persisted, result.Stale, result.Requeued,
		)
	}()
	go a.sessionService.StartSweeper(ctx)
	if a.battleHandler != nil {
		go a.battleHandler.StartCustodySweeper(ctx)
	}

	errCh := make(chan error, 1)
	go func() {
		a.logger.Printf("game server listening on %s", a.server.Addr)
		errCh <- a.server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// HTTP Shutdown 先关闭监听入口；WebSocket 已升级为劫持连接，必须由 Hub 主动关闭并等待处理循环退出。
		httpShutdownDone := make(chan error, 1)
		go func() {
			httpShutdownDone <- a.server.Shutdown(shutdownCtx)
		}()
		var websocketErr error
		if a.wsHub != nil {
			websocketErr = a.wsHub.Shutdown(shutdownCtx)
		}
		httpErr := <-httpShutdownDone
		return errors.Join(httpErr, websocketErr)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (a *App) closeResources() {
	for _, closer := range a.cleanupClosers {
		if closer == nil {
			continue
		}
		if err := closer.Close(); err != nil {
			a.logger.Printf("close resource: %v", err)
		}
	}
}
