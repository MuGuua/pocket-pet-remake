package wstransport

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"pocket-pet-remake/server/internal/module/equipment"
	"pocket-pet-remake/server/internal/module/monster"
	"pocket-pet-remake/server/internal/module/pet"
	"pocket-pet-remake/server/internal/module/player"
	"pocket-pet-remake/server/internal/module/quest"
	"pocket-pet-remake/server/internal/module/runtimeview"
	"pocket-pet-remake/server/internal/module/session"
	"pocket-pet-remake/server/internal/module/storyprogress"
	"pocket-pet-remake/server/internal/module/wallet"
	"pocket-pet-remake/server/internal/module/world"
	"pocket-pet-remake/server/internal/platform/errcode"
	"pocket-pet-remake/server/internal/platform/telemetry"
	"pocket-pet-remake/server/internal/protocol"
)

type packetSender interface {
	ID() string
	SendPacket(packet *protocol.Packet) error
	Close() error
}

type WorldHandler struct {
	sessionService    *session.Service
	playerService     *player.Service
	petService        *pet.Service
	questService      *quest.Service
	walletService     *wallet.Service
	worldService      *world.Service
	monsterService    *monster.Service
	equipmentService  *equipment.Service
	runtimeSnapshots  *runtimeview.Service
	storyService      *storyprogress.Service
	movementPersister movementFinalPersister
	presenceMu        sync.RWMutex
	playerScenes      map[uint64]uint32
	playerOwners      map[uint64]string
	// 按场景反向索引当前进程内的玩家，和正向索引始终由 presenceMu 同步维护。
	scenePlayers map[uint32]map[uint64]struct{}
	aoi          *worldAOI
	relay        *worldRelay
}

func NewWorldHandler(sessionService *session.Service, playerService *player.Service, petService *pet.Service, questService *quest.Service, walletService *wallet.Service, worldService *world.Service, monsterService *monster.Service, equipmentService *equipment.Service) *WorldHandler {
	handler := &WorldHandler{
		sessionService:   sessionService,
		playerService:    playerService,
		petService:       petService,
		questService:     questService,
		walletService:    walletService,
		worldService:     worldService,
		monsterService:   monsterService,
		equipmentService: equipmentService,
		playerScenes:     make(map[uint64]uint32),
		playerOwners:     make(map[uint64]string),
		scenePlayers:     make(map[uint32]map[uint64]struct{}),
	}
	if worldService != nil {
		config := worldService.AOIConfigSnapshot()
		if config.Enabled {
			handler.aoi = newWorldAOI(config, handler)
		}
	}
	return handler

}

// SetRuntimeSnapshotService 注入统一运行时快照刷新入口。
func (h *WorldHandler) SetRuntimeSnapshotService(service *runtimeview.Service) {
	if h == nil {
		return
	}
	h.runtimeSnapshots = service
}

// SetStoryProgressService 注入玩家剧情进度服务，用于场景进入时触发一次性过场。
func (h *WorldHandler) SetStoryProgressService(service *storyprogress.Service) {
	if h == nil {
		return
	}
	h.storyService = service
}

// SetMovementFinalPersister 注入关键移动节点的最终位置写回入口。
// handler 只依赖最小接口，避免传输层反向依赖应用包形成循环引用。
func (h *WorldHandler) SetMovementFinalPersister(persister movementFinalPersister) {
	if h == nil {
		return
	}
	h.movementPersister = persister
}

// BuildWorldSnapshotForPlayer reuses the same authority path as enter-world so
// reconnect can recover the current world view without duplicating scene logic.
func (h *WorldHandler) BuildWorldSnapshotForPlayer(ctx context.Context, playerID uint64) (*protocol.EnterWorldResp, error) {
	snapshot, _, err := h.buildWorldSnapshotForPlayer(ctx, playerID, nil)
	return snapshot, err
}

// BuildReconnectWorldSnapshot 优先使用同一会话在 Redis中的最新权威场景和坐标构建重连快照。
func (h *WorldHandler) BuildReconnectWorldSnapshot(ctx context.Context, sess *session.Session) (*protocol.EnterWorldResp, error) {
	if sess == nil {
		return nil, session.ErrSessionNotFound
	}
	var movementState *world.MovementState
	if h.worldService != nil && h.worldService.MovementStateEnabled() {
		state, err := h.worldService.LoadMovementState(ctx, sess.PlayerID)
		if err == nil {
			if state.SessionID != sess.ID {
				return nil, world.ErrMovementSessionMismatch
			}
			movementState = state
		} else if !errors.Is(err, world.ErrMovementStateNotFound) {
			return nil, err
		}
	}
	snapshot, positionVersion, err := h.buildWorldSnapshotForPlayer(ctx, sess.PlayerID, movementState)
	if err != nil {
		return nil, err
	}
	if movementState == nil || movementState.SceneID != snapshot.SceneID {
		if err := h.initializeMovementState(ctx, sess, snapshot, positionVersion); err != nil {
			return nil, err
		}
	}
	return snapshot, nil
}

// buildWorldSnapshotForPlayer 允许重连使用 Redis 运行态位置；其他入口继续使用 PostgreSQL 永久位置。
// 第二个返回值是构建快照所依据的位置版本，Redis 状态缺失时必须用它恢复单调递增基线。
func (h *WorldHandler) buildWorldSnapshotForPlayer(ctx context.Context, playerID uint64, movementState *world.MovementState) (*protocol.EnterWorldResp, uint64, error) {
	var refreshed runtimeview.RefreshResult
	if h.runtimeSnapshots != nil {
		var err error
		refreshed, err = h.runtimeSnapshots.RefreshPlayerRuntimeSnapshotsWithResult(ctx, playerID)
		if err != nil {
			return nil, 0, err
		}
	}
	var profile *player.Profile
	var err error
	if refreshed.Player {
		profile, err = h.playerService.GetPreparedBattleProfile(ctx, playerID)
	} else {
		profile, err = h.playerService.GetBattleReadyProfile(ctx, playerID)
	}
	if err != nil {
		return nil, 0, err
	}
	authoritativeSceneID := profile.SceneID
	authoritativePos := world.Vec2i{X: profile.PosX, Y: profile.PosY}
	positionVersion := profile.PositionVersion
	if movementState != nil {
		authoritativeSceneID = movementState.SceneID
		authoritativePos = movementState.PersistedPos
		positionVersion = movementState.PositionVersion
	}
	var lineup []pet.LineupPet
	if refreshed.Pets {
		lineup, err = h.petService.ListPreparedLineup(ctx, playerID)
	} else {
		lineup, err = h.petService.ListLineup(ctx, playerID)
	}
	if err != nil {
		return nil, 0, err
	}
	snapshot, err := h.worldService.GetSceneSnapshot(ctx, playerID, authoritativeSceneID, authoritativePos)
	if err != nil {
		// 当玩家档案中的 scene_id 已失效时，服务端直接把人物修正到默认市场，
		// 避免客户端因为拿不到世界快照而一直停留在 ERROR_PUSH。
		if errors.Is(err, world.ErrSnapshotUnavailable) {
			fallbackPos := world.FallbackSpawnPos()
			if updateErr := h.playerService.UpdatePosition(ctx, playerID, world.FallbackSceneID, fallbackPos.X, fallbackPos.Y); updateErr != nil {
				return nil, 0, updateErr
			}
			profile.SceneID = world.FallbackSceneID
			profile.PosX = fallbackPos.X
			profile.PosY = fallbackPos.Y
			authoritativeSceneID = world.FallbackSceneID
			authoritativePos = fallbackPos
			snapshot, err = h.worldService.GetSceneSnapshot(ctx, playerID, profile.SceneID, fallbackPos)
		}
		if err != nil {
			return nil, 0, err
		}
	}
	legacyGold := profile.Gold
	if h.walletService != nil {
		walletSnapshot, err := h.walletService.GetRuntimeWallet(ctx, playerID)
		if err != nil {
			return nil, 0, err
		}
		legacyGold = legacyGoldFromWalletSnapshot(walletSnapshot)
	}
	wildEncounter, err := h.loadWildEncounterConfig(ctx, snapshot.SceneID)
	if err != nil {
		return nil, 0, err
	}
	playerSnapshot := toProtocolPlayerSnapshot(profile)
	playerSnapshot.Gold = legacyGold
	if h.equipmentService != nil {
		equippedItems, err := h.equipmentService.ListEquipped(ctx, playerID)
		if err != nil {
			return nil, 0, err
		}
		playerSnapshot.EquippedItems = toProtocolEquippedItems(equippedItems)
	}
	nearbyEntities := toProtocolEntities(snapshot.NearbyEntities)
	if h.aoi != nil {
		nearbyEntities = h.aoiWorldEntities(ctx, playerID, snapshot.SceneID, authoritativePos, nearbyEntities)
	} else {
		nearbyEntities = h.appendOnlinePlayerEntities(ctx, playerID, snapshot.SceneID, nearbyEntities)
	}
	response := &protocol.EnterWorldResp{
		Self: protocol.PlayerBrief{
			PlayerID: profile.PlayerID,
			Name:     profile.Name,
			Level:    profile.Level,
		},
		Player:         playerSnapshot,
		SceneID:        snapshot.SceneID,
		SelfPos:        protocol.Vec2i{X: snapshot.SelfPos.X, Y: snapshot.SelfPos.Y},
		SceneVersion:   snapshot.SceneVersion,
		NearbyEntities: nearbyEntities,
		Lineup:         toProtocolLineup(lineup, h.petService.ResolveSkinID),
		Gold:           legacyGold,
		WildEncounter:  wildEncounter,
	}
	if movementState != nil && authoritativeSceneID == movementState.SceneID {
		precisePos := protocol.Vec2i{X: movementState.PrecisePos.X, Y: movementState.PrecisePos.Y}
		response.SelfPrecisePos = &precisePos
	}
	return response, positionVersion, nil
}

func (h *WorldHandler) HandleEnterWorld(conn packetSender, packet *protocol.Packet) error {
	var request protocol.EnterWorldReq
	if err := protocol.UnmarshalBody(packet.Body, &request); err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeInvalidPacket, "invalid enter world body")
	}

	sess, err := h.sessionService.GetByConnID(conn.ID())
	if err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeSessionInvalid, "session invalid")
	}

	ctx := context.Background()
	responseBody, positionVersion, err := h.buildWorldSnapshotForPlayer(ctx, sess.PlayerID, nil)
	if err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeWorldEnterFailed, "load scene snapshot failed", err)
	}
	if err := h.prepareMovementState(ctx, sess, responseBody, positionVersion, true); err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeWorldEnterFailed, "initialize movement state failed", err)
	}
	responsePacket, err := protocol.NewJSONPacket(protocol.CmdEnterWorldResp, packet.Seq, errcode.WSCodeSuccess, responseBody)
	if err != nil {
		return err
	}
	var questBefore []quest.Summary
	if h.questService != nil {
		questBefore, _ = listQuestSummaries(ctx, h.questService, sess.PlayerID)
		_, _ = h.questService.HandleEvent(ctx, quest.Event{
			PlayerID:  sess.PlayerID,
			EventType: "ENTER_SCENE",
			SceneID:   responseBody.SceneID,
			Count:     1,
		})
	}
	if err := conn.SendPacket(responsePacket); err != nil {
		return err
	}
	h.enterPlayerScene(ctx, sess.PlayerID, responseBody.SceneID, responseBody.NearbyEntities)
	if h.questService != nil {
		_ = pushQuestDiff(ctx, conn, h.questService, sess.PlayerID, questBefore)
	}
	return h.pushPendingSceneTrigger(ctx, conn, sess.PlayerID, responseBody.SceneID)
}

func (h *WorldHandler) HandleMoveIntent(conn packetSender, packet *protocol.Packet) error {
	var request protocol.MoveIntentReq
	if err := protocol.UnmarshalBody(packet.Body, &request); err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeInvalidPacket, "invalid move intent body")
	}

	sess, err := h.sessionService.GetByConnID(conn.ID())
	if err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeSessionInvalid, "session invalid")
	}

	ctx := context.Background()
	isSceneTransfer := request.MapTeleport || request.TargetSceneID != 0 && request.TargetSceneID != request.SceneID
	transitionStartedAt := time.Now()

	// Redis 已经承接普通移动在线状态时，world 领域用例会自行加载当前场景与位置。
	// 因此热路径不再同步查询 PostgreSQL；切图和未装配 Redis 的旧服务仍读取永久档案。
	if !isSceneTransfer && h.worldService != nil && h.worldService.MovementStateEnabled() {
		return h.handleSameSceneMovement(ctx, conn, packet, sess, request, 0, world.Vec2i{})
	}

	// 永久档案与 Redis 权威移动状态互不依赖，并行读取让关键路径只承担较慢的那一次往返。
	// 切图结果同时依赖两者：档案提供等级，Redis 提供最新场景与精确坐标。
	movementStateEnabled := h.worldService != nil && h.worldService.MovementStateEnabled()
	var (
		profile              *player.WorldTransferProfile
		profileErr           error
		profileElapsed       time.Duration
		currentMovementState *world.MovementState
		redisLoadElapsed     time.Duration
	)
	loadStartedAt := time.Now()
	if movementStateEnabled {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			profileStartedAt := time.Now()
			profile, profileErr = h.playerService.GetWorldTransferProfile(ctx, sess.PlayerID)
			profileElapsed = time.Since(profileStartedAt)
		}()
		go func() {
			defer wg.Done()
			redisLoadStartedAt := time.Now()
			currentMovementState, err = h.worldService.LoadMovementState(ctx, sess.PlayerID)
			redisLoadElapsed = time.Since(redisLoadStartedAt)
		}()
		wg.Wait()
	} else {
		profileStartedAt := time.Now()
		profile, profileErr = h.playerService.GetWorldTransferProfile(ctx, sess.PlayerID)
		profileElapsed = time.Since(profileStartedAt)
	}
	// 两项读取同时失败时优先返回档案错误，保持原有回包语义。
	if profileErr != nil {
		return sendError(conn, packet.Seq, errcode.WSCodePlayerNotFound, "player not found")
	}
	if movementStateEnabled && err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeWorldMoveFailed, "load movement state failed", err)
	}
	if !isSceneTransfer {
		return h.handleSameSceneMovement(ctx, conn, packet, sess, request, profile.SceneID, world.Vec2i{X: profile.PosX, Y: profile.PosY})
	}

	currentPos := world.Vec2i{X: profile.PosX, Y: profile.PosY}
	authoritativeSceneID := profile.SceneID
	if movementStateEnabled {
		if currentMovementState.SessionID != sess.ID {
			return h.sendMovementStateRejected(conn, packet.Seq, request.MoveSeq, currentMovementState, world.ErrMovementSessionMismatch)
		}
		authoritativeSceneID = currentMovementState.SceneID
		currentPos = currentMovementState.PersistedPos
	}
	loadElapsed := time.Since(loadStartedAt)
	log.Printf(
		"[SceneTransition][Server] request player_id=%d seq=%d move_seq=%d from_scene=%d profile_scene=%d target_scene=%d portal=%d current_pos=(%d,%d)",
		sess.PlayerID, packet.Seq, request.MoveSeq, request.SceneID, authoritativeSceneID, request.TargetSceneID, request.PortalID, currentPos.X, currentPos.Y,
	)
	if request.SceneID != authoritativeSceneID {
		log.Printf("[SceneTransition][Server] reject player_id=%d reason=scene_mismatch request_scene=%d profile_scene=%d", sess.PlayerID, request.SceneID, authoritativeSceneID)
		return h.sendMoveRejectedWithResync(conn, packet.Seq, request.MoveSeq, authoritativeSceneID, currentPos, "scene mismatch")
	}

	var redisReserveElapsed time.Duration
	if currentMovementState != nil {
		redisReserveStartedAt := time.Now()
		previousState := *currentMovementState
		nextState := previousState
		nextState.LastMoveSeq = request.MoveSeq
		nextState.LastServerTickMS = time.Now().UnixMilli()
		if stateErr := h.worldService.AdvanceLoadedMovementState(ctx, previousState, &nextState); stateErr != nil {
			return h.sendMovementStateRejected(conn, packet.Seq, request.MoveSeq, currentMovementState, stateErr)
		}
		// CAS 成功后的 nextState 已包含递增的位置版本，无需再次 GET Redis。
		currentMovementState = &nextState
		redisReserveElapsed = time.Since(redisReserveStartedAt)
	}

	evaluateStartedAt := time.Now()
	var decision *world.MoveDecision
	if request.MapTeleport {
		decision, err = h.worldService.EvaluateMapTeleport(ctx, sess.PlayerID, profile.Level, authoritativeSceneID, currentPos, request.TargetSceneID)
	} else {
		decision, err = h.worldService.EvaluateTransfer(ctx, sess.PlayerID, profile.Level, authoritativeSceneID, currentPos, request.TargetSceneID, request.PortalID)
	}
	evaluateElapsed := time.Since(evaluateStartedAt)
	if err != nil {
		log.Printf("[SceneTransition][Server] evaluate failed player_id=%d elapsed_ms=%d err=%v", sess.PlayerID, evaluateElapsed.Milliseconds(), err)
		return sendError(conn, packet.Seq, errcode.WSCodeWorldMoveFailed, "evaluate move failed")
	}
	log.Printf(
		"[SceneTransition][Server] decision player_id=%d accepted=%t from_scene=%d to_scene=%d spawn=(%d,%d) reason=%s",
		sess.PlayerID, decision.Accepted, authoritativeSceneID, decision.ToSceneID, decision.SpawnPos.X, decision.SpawnPos.Y, decision.Reason,
	)

	// 无待播剧情时用版本和序号关联两阶段推送，同图传送仍走完整快照。
	var fastVersion, transferSeq uint32
	if decision.Accepted && !decision.HasPendingStory && decision.ToSceneID != authoritativeSceneID && request.MoveSeq != 0 && decision.SceneVersion != 0 {
		fastVersion, transferSeq = decision.SceneVersion, request.MoveSeq
	}
	responsePacket, err := protocol.NewJSONPacket(protocol.CmdMoveIntentResp, packet.Seq, errcode.WSCodeSuccess, protocol.MoveIntentResp{
		SceneVersion: fastVersion,
		Accepted:     decision.Accepted,
		MoveSeq:      request.MoveSeq,
		SceneID:      decision.ToSceneID,
		CorrectedPos: protocol.Vec2i{X: decision.SpawnPos.X, Y: decision.SpawnPos.Y},
		Reason:       decision.Reason,
	})
	if err != nil {
		return err
	}
	if !decision.Accepted {
		if err := conn.SendPacket(responsePacket); err != nil {
			log.Printf("[SceneTransition][Server] response send failed player_id=%d err=%v", sess.PlayerID, err)
			return err
		}
		log.Printf("[SceneTransition][Server] rejected transfer resync player_id=%d scene=%d pos=(%d,%d)", sess.PlayerID, authoritativeSceneID, currentPos.X, currentPos.Y)
		return h.sendWorldResync(conn, authoritativeSceneID, currentPos)
	}

	persistStartedAt := time.Now()
	if currentMovementState != nil {
		targetState, stateErr := h.buildMovementStateAfterTransfer(sess, decision, request.MoveSeq, currentMovementState.PositionVersion, profile.PositionVersion)
		if stateErr != nil {
			return sendError(conn, packet.Seq, errcode.WSCodeWorldMoveFailed, "build movement state after transfer failed", stateErr)
		}
		applied, persistErr := h.persistTransferMovementState(ctx, targetState)
		if persistErr != nil {
			log.Printf("[SceneTransition][Server] versioned position persist failed player_id=%d err=%v", sess.PlayerID, persistErr)
			return sendError(conn, packet.Seq, errcode.WSCodeWorldMoveFailed, "update player position failed", persistErr)
		}
		if !applied {
			return sendError(conn, packet.Seq, errcode.WSCodeWorldMoveFailed, "player position version conflict")
		}
		if err := h.resetMovementStateAfterTransfer(ctx, targetState); err != nil {
			return sendError(conn, packet.Seq, errcode.WSCodeWorldMoveFailed, "reset movement state after transfer failed", err)
		}
	} else if err := h.playerService.UpdatePosition(ctx, sess.PlayerID, decision.ToSceneID, decision.SpawnPos.X, decision.SpawnPos.Y); err != nil {
		// 未装配 Redis 的旧服务没有位置版本，只保留原同步写入作为兼容分支。
		log.Printf("[SceneTransition][Server] legacy position persist failed player_id=%d err=%v", sess.PlayerID, err)
		return sendError(conn, packet.Seq, errcode.WSCodeWorldMoveFailed, "update player position failed")
	}
	persistElapsed := time.Since(persistStartedAt)
	if err := conn.SendPacket(responsePacket); err != nil {
		log.Printf("[SceneTransition][Server] response send failed player_id=%d err=%v", sess.PlayerID, err)
		return err
	}
	log.Printf("[SceneTransition][Server] MOVE_INTENT_RESP sent player_id=%d accepted=true scene=%d core_ms=%d", sess.PlayerID, decision.ToSceneID, time.Since(transitionStartedAt).Milliseconds())
	log.Printf("[SceneTransition][Server] position persisted player_id=%d scene=%d pos=(%d,%d)", sess.PlayerID, decision.ToSceneID, decision.SpawnPos.X, decision.SpawnPos.Y)
	// 同地图快速传送只更新权威坐标并同步 AOI，不重复触发离开/进入场景和 ENTER_SCENE 任务事件。
	if request.MapTeleport && decision.ToSceneID == authoritativeSceneID {
		movementConfig, _ := h.worldService.MovementConfigSnapshot()
		movementServerTick := time.Now().UnixMilli()
		h.enterPlayerScene(ctx, sess.PlayerID, authoritativeSceneID)
		h.broadcastEntityMove(
			authoritativeSceneID,
			decision.SceneVersion,
			sess.PlayerID,
			request.MoveSeq,
			currentPos,
			decision.SpawnPos,
			normalizePreciseMovementPosition(decision.SpawnPos, nil),
			normalizeMovementFacing(currentPos, decision.SpawnPos, nil),
			false,
			movementConfig.SpeedMilliCellsPerSecond,
			movementServerTick,
			// 快速传送落点由服务端决定，不存在客户端采样时间。
			0,
			conn.ID(),
		)
		snapshotStartedAt := time.Now()
		err := h.sendWorldResync(conn, authoritativeSceneID, decision.SpawnPos)
		h.logSceneTransferTiming(sess.PlayerID, loadElapsed, profileElapsed, redisLoadElapsed, redisReserveElapsed, evaluateElapsed, persistElapsed, time.Since(snapshotStartedAt), time.Since(transitionStartedAt))
		return err
	}
	// 先更新进程内场景索引并推送基础权威快照，客户端无需等待多人资料、宠物或任务查询即可完成换图。
	h.movePlayerScenePresence(sess.PlayerID, authoritativeSceneID, decision.ToSceneID)
	snapshotStartedAt := time.Now()
	if err := h.sendWorldResyncWithOnlinePlayers(conn, decision.ToSceneID, decision.SpawnPos, false, transferSeq); err != nil {
		return err
	}
	h.logSceneTransferTiming(sess.PlayerID, loadElapsed, profileElapsed, redisLoadElapsed, redisReserveElapsed, evaluateElapsed, persistElapsed, time.Since(snapshotStartedAt), time.Since(transitionStartedAt))
	sceneID := decision.ToSceneID
	// 同场景玩家互相感知必须同步：新玩家需要立刻看到同屏其他人，旁观者也需要立刻看到新玩家。
	h.syncPlayerSceneEntities(ctx, conn, sess.PlayerID, sceneID)
	if h.questService != nil {
		changedQuests, questErr := h.questService.HandleProgressEvent(ctx, quest.Event{
			PlayerID:  sess.PlayerID,
			EventType: "ENTER_SCENE",
			SceneID:   sceneID,
			Count:     1,
		})
		if questErr == nil {
			_ = pushQuestUpdates(conn, changedQuests)
		}
	}
	// 任务推进后才做最终剧情判定，避免漏掉本次进图刚刚满足的条件。
	if decision.HasPendingStory || transferSeq == 0 {
		return h.pushPendingSceneTrigger(ctx, conn, sess.PlayerID, decision.ToSceneID)
	}
	return nil
}

// handleSameSceneMovement 记录客户端上报的同场景位置，并把表现状态广播给同场景其他玩家。
// 普通移动是单向上报：服务端不计算、不纠正本机坐标，也不会向上报者发送 MOVE_INTENT_RESP 或 WORLD_RESYNC_PUSH。
func (h *WorldHandler) handleSameSceneMovement(
	ctx context.Context,
	conn packetSender,
	_ *protocol.Packet,
	sess *session.Session,
	request protocol.MoveIntentReq,
	profileSceneID uint32,
	profilePos world.Vec2i,
) error {
	// 未携带坐标的旧客户端心跳没有可广播内容，直接静默结束。
	if request.TargetPos == nil {
		return nil
	}

	currentPos := profilePos
	reportedPos := world.Vec2i{X: request.TargetPos.X, Y: request.TargetPos.Y}
	reportedPrecisePos := normalizePreciseMovementPosition(reportedPos, request.PrecisePos)
	authoritativeSceneID := profileSceneID
	var sceneVersion uint32
	serverTick := time.Now().UnixMilli()
	reportedFacing := normalizeMovementFacing(currentPos, reportedPos, request.Facing)
	reportedMoving := normalizeMovementState(currentPos, reportedPos, request.Moving)
	var movementSpeed uint32
	var stoppedMoving bool
	movementStateEnabled := h.worldService != nil && h.worldService.MovementStateEnabled()

	if movementStateEnabled {
		movementResult, stateErr := h.worldService.MovePlayer(ctx, world.MovePlayerInput{
			PlayerID:      sess.PlayerID,
			SessionID:     sess.ID,
			SceneID:       request.SceneID,
			MoveSeq:       request.MoveSeq,
			CandidatePos:  world.Vec2i{X: reportedPrecisePos.X, Y: reportedPrecisePos.Y},
			CandidateCell: reportedPos,
			HasCandidate:  true,
			Facing:        toWorldMovementInput(request.Facing),
			Moving:        request.Moving,
			ServerTickMS:  serverTick,
		})
		if stateErr != nil {
			// 权威状态已丢失时不能永远丢弃后续移动；关闭后复用既有重连流程，从持久化位置重建。
			if errors.Is(stateErr, world.ErrMovementStateNotFound) {
				_ = conn.Close()
			}
			// 旧会话、错误场景、倒退序号或短时仓储异常都只丢弃本次表现上报，禁止触发本机坐标回退。
			log.Printf(
				"discard same-scene movement report player_id=%d session_id=%s scene_id=%d move_seq=%d: %v",
				sess.PlayerID,
				sess.ID,
				request.SceneID,
				request.MoveSeq,
				stateErr,
			)
			return nil
		}
		currentPos = movementResult.PreviousState.PersistedPos
		authoritativeSceneID = movementResult.State.SceneID
		sceneVersion = movementResult.State.SceneVersion
		reportedPos = movementResult.State.PersistedPos
		reportedPrecisePos = protocol.Vec2i{X: movementResult.State.PrecisePos.X, Y: movementResult.State.PrecisePos.Y}
		reportedFacing = protocol.Vec2i{X: movementResult.State.Facing.X, Y: movementResult.State.Facing.Y}
		reportedMoving = movementResult.State.Moving
		movementSpeed = movementResult.State.Speed
		stoppedMoving = movementResult.PreviousState.Moving && !movementResult.State.Moving
	} else {
		if request.SceneID != authoritativeSceneID {
			log.Printf(
				"discard same-scene movement report player_id=%d request_scene=%d profile_scene=%d: scene mismatch",
				sess.PlayerID,
				request.SceneID,
				authoritativeSceneID,
			)
			return nil
		}
		// 未装配 Redis 的兼容服务仍保存客户端整数坐标，但失败只记录日志，不向客户端发送纠偏响应。
		if reportedPos != currentPos {
			if err := h.playerService.UpdatePosition(ctx, sess.PlayerID, authoritativeSceneID, reportedPos.X, reportedPos.Y); err != nil {
				log.Printf("persist same-scene movement report failed player_id=%d: %v", sess.PlayerID, err)
				return nil
			}
		}
	}

	h.enterPlayerScene(ctx, sess.PlayerID, authoritativeSceneID)
	h.broadcastEntityMove(
		authoritativeSceneID,
		sceneVersion,
		sess.PlayerID,
		request.MoveSeq,
		currentPos,
		reportedPos,
		reportedPrecisePos,
		reportedFacing,
		reportedMoving,
		movementSpeed,
		serverTick,
		request.ClientTick,
		conn.ID(),
	)
	if stoppedMoving {
		go h.persistStoppedMovement(sess.PlayerID)
	}
	return nil
}

// movementCorrectionPolicy 返回当前数据库移动配置派生的客户端纠偏阈值。
// 配置尚未装配时返回零值，旧服务兼容客户端会继续保留本地预测而不会使用代码常量兜底。
func (h *WorldHandler) movementCorrectionPolicy() world.MovementCorrectionPolicy {
	if h == nil || h.worldService == nil {
		return world.MovementCorrectionPolicy{}
	}
	policy, err := h.worldService.MovementCorrectionPolicySnapshot()
	if err != nil {
		return world.MovementCorrectionPolicy{}
	}
	return policy
}

// initializeMovementState 用进入世界快照初始化当前会话的 Redis 权威移动状态。
// positionVersion 来自 PostgreSQL 档案或已有 Redis 状态，确保缓存重建后不会重新从零产生旧版本。
func (h *WorldHandler) initializeMovementState(ctx context.Context, sess *session.Session, snapshot *protocol.EnterWorldResp, positionVersion uint64) error {
	if h.worldService == nil || !h.worldService.MovementStateEnabled() || sess == nil || snapshot == nil {
		return nil
	}
	config, err := h.worldService.MovementConfigSnapshot()
	if err != nil {
		return err
	}
	return h.worldService.InitializeMovementState(ctx, world.MovementState{
		PlayerID: sess.PlayerID, SessionID: sess.ID, SceneID: snapshot.SceneID, SceneVersion: snapshot.SceneVersion,
		PrecisePos:   world.Vec2i{X: snapshot.SelfPos.X * movementPositionFixedScale, Y: snapshot.SelfPos.Y * movementPositionFixedScale},
		PersistedPos: world.Vec2i{X: snapshot.SelfPos.X, Y: snapshot.SelfPos.Y},
		Speed:        config.SpeedMilliCellsPerSecond, LastServerTickMS: time.Now().UnixMilli(), PositionVersion: positionVersion,
	})
}

// prepareMovementState 保留同一会话的现有状态；新登录会话可以覆盖旧会话，重连则必须严格匹配。
func (h *WorldHandler) prepareMovementState(ctx context.Context, sess *session.Session, snapshot *protocol.EnterWorldResp, positionVersion uint64, replaceMismatchedSession bool) error {
	if h.worldService == nil || !h.worldService.MovementStateEnabled() || sess == nil || snapshot == nil {
		return nil
	}
	state, err := h.worldService.LoadMovementState(ctx, sess.PlayerID)
	if err == nil {
		if state.SessionID == sess.ID {
			return nil
		}
		if !replaceMismatchedSession {
			return world.ErrMovementSessionMismatch
		}
		return h.initializeMovementState(ctx, sess, snapshot, positionVersion)
	}
	if !errors.Is(err, world.ErrMovementStateNotFound) {
		return err
	}
	return h.initializeMovementState(ctx, sess, snapshot, positionVersion)
}

// buildMovementStateAfterTransfer 构造严格高于 Redis 与 PostgreSQL 已知版本的目标场景状态。
// 切图落点来自服务端判定，客户端请求中的坐标不会参与永久位置写回。
func (h *WorldHandler) buildMovementStateAfterTransfer(sess *session.Session, decision *world.MoveDecision, moveSeq uint32, redisVersion uint64, postgresVersion uint64) (world.MovementState, error) {
	if h.worldService == nil || sess == nil || decision == nil {
		return world.MovementState{}, fmt.Errorf("movement transfer dependencies are required")
	}
	config, err := h.worldService.MovementConfigSnapshot()
	if err != nil {
		return world.MovementState{}, err
	}
	baseVersion := redisVersion
	if postgresVersion > baseVersion {
		baseVersion = postgresVersion
	}
	if baseVersion == ^uint64(0) {
		return world.MovementState{}, fmt.Errorf("movement position version exhausted")
	}
	return world.MovementState{
		PlayerID: sess.PlayerID, SessionID: sess.ID, SceneID: decision.ToSceneID, SceneVersion: decision.SceneVersion,
		PrecisePos:   world.Vec2i{X: decision.SpawnPos.X * movementPositionFixedScale, Y: decision.SpawnPos.Y * movementPositionFixedScale},
		PersistedPos: decision.SpawnPos, Speed: config.SpeedMilliCellsPerSecond, LastMoveSeq: moveSeq,
		LastServerTickMS: time.Now().UnixMilli(), PositionVersion: baseVersion + 1,
	}, nil
}

// persistTransferMovementState 在重建 Redis 场景代次前先完成版本化永久位置写回。
// 正式装配使用统一 persister；测试或旧装配缺失该接口时仍复用 player.Service 的条件更新能力。
func (h *WorldHandler) persistTransferMovementState(ctx context.Context, state world.MovementState) (bool, error) {
	if h.movementPersister != nil {
		return h.movementPersister.PersistMovementState(ctx, state)
	}
	return h.playerService.UpdatePositionIfNewer(ctx, state.PlayerID, state.SceneID, state.PersistedPos.X, state.PersistedPos.Y, state.PositionVersion)
}

// resetMovementStateAfterTransfer 使用已经成功写入 PostgreSQL 的同一版本重建目标场景 Redis 状态。
func (h *WorldHandler) resetMovementStateAfterTransfer(ctx context.Context, state world.MovementState) error {
	if h.worldService == nil || !h.worldService.MovementStateEnabled() {
		return nil
	}
	return h.worldService.InitializeMovementState(ctx, state)
}

// persistStoppedMovement 在停止包响应和广播完成后异步写回最新权威位置。
// 若玩家在 goroutine 执行前再次移动，persister 会读取更新后的 Redis 状态，因此不会把旧停止位置覆盖到数据库。
func (h *WorldHandler) persistStoppedMovement(playerID uint64) {
	if err := persistPlayerMovementWithTimeout(h.movementPersister, playerID); err != nil {
		log.Printf("persist stopped movement failed player_id=%d: %v", playerID, err)
	}
}

// sendMovementStateRejected 返回当前 Redis权威位置，使客户端解除 pending 并保留后续纠偏依据。
func (h *WorldHandler) sendMovementStateRejected(conn packetSender, packetSeq uint32, moveSeq uint32, current *world.MovementState, cause error) error {
	correctionPolicy := h.movementCorrectionPolicy()
	responsePacket, err := protocol.NewJSONPacket(protocol.CmdMoveIntentResp, packetSeq, errcode.WSCodeSuccess, protocol.MoveIntentResp{
		Accepted: false, MoveSeq: moveSeq, SceneID: current.SceneID,
		CorrectedPos:             protocol.Vec2i{X: current.PersistedPos.X, Y: current.PersistedPos.Y},
		CorrectedPrecisePos:      protocol.Vec2i{X: current.PrecisePos.X, Y: current.PrecisePos.Y},
		ServerTick:               current.LastServerTickMS,
		Speed:                    current.Speed,
		CorrectionIgnoreDistance: correctionPolicy.IgnoreDistanceMilli,
		CorrectionSnapDistance:   correctionPolicy.SnapDistanceMilli,
		Reason:                   cause.Error(),
	})
	if err != nil {
		return err
	}
	return conn.SendPacket(responsePacket)
}

func toWorldMovementFacing(facing protocol.Vec2i) world.Vec2i {
	return world.Vec2i{X: facing.X, Y: facing.Y}
}

func toWorldMovementInput(input *protocol.Vec2i) *world.Vec2i {
	if input == nil {
		return nil
	}
	value := toWorldMovementFacing(*input)
	return &value
}

// HandleSessionDisconnect 从在线场景索引移除玩家，并通知原场景剩余客户端删除远端角色。
func (h *WorldHandler) HandleSessionDisconnect(playerID uint64) {
	h.presenceMu.Lock()
	sceneID, exists := h.playerScenes[playerID]
	owner := h.playerOwners[playerID]
	delete(h.playerOwners, playerID)
	delete(h.playerScenes, playerID)
	if exists {
		h.removeScenePlayerLocked(sceneID, playerID)
	}
	h.presenceMu.Unlock()
	if !exists {
		return
	}
	relayPacket, _ := protocol.NewJSONPacket(protocol.CmdEntityLeavePush, 0, 0, protocol.EntityLeavePush{SceneID: sceneID, EntityID: playerID})
	h.publishSceneEvent(sceneID, playerID, relayPacket, owner)
	if h.worldService != nil && owner != "" {
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			if err := h.worldService.UnmarkSceneOnline(ctx, playerID, owner); err != nil {
				log.Printf("unmark scene online player_id=%d: %v", playerID, err)
			}
		}()
	}
	if h.aoi != nil {
		h.aoi.remove(playerID)
		return
	}
	h.broadcastEntityLeave(sceneID, playerID)
}

// appendOnlinePlayerEntities 把进程内已进入世界的同场景玩家合并到数据库场景实体快照。
func (h *WorldHandler) appendOnlinePlayerEntities(ctx context.Context, selfPlayerID uint64, sceneID uint32, entities []protocol.EntityBrief) []protocol.EntityBrief {
	h.syncRelayScene(ctx, sceneID)
	seenEntityIDs := make(map[uint64]struct{}, len(entities))
	playerIDs := make([]uint64, 0, len(entities))
	for _, entity := range entities {
		seenEntityIDs[entity.EntityID] = struct{}{}
		if entity.EntityType == 1 && entity.PlayerID != 0 && entity.PlayerID != selfPlayerID {
			playerIDs = append(playerIDs, entity.PlayerID)
		}
	}
	for _, playerID := range h.playerIDsInScene(sceneID, selfPlayerID) {
		if _, exists := seenEntityIDs[playerID]; exists {
			continue
		}
		playerIDs = append(playerIDs, playerID)
	}
	worldPlayers := h.loadPlayerEntities(ctx, playerIDs)
	for index := range entities {
		entity := entities[index]
		if entity.EntityType != 1 || entity.PlayerID == 0 || entity.PlayerID == selfPlayerID {
			continue
		}
		if worldPlayer, exists := worldPlayers[entity.PlayerID]; exists {
			entities[index] = worldPlayer
		}
	}
	for _, playerID := range playerIDs {
		if _, exists := seenEntityIDs[playerID]; exists {
			continue
		}
		if entity, exists := worldPlayers[playerID]; exists {
			entities = append(entities, entity)
			seenEntityIDs[playerID] = struct{}{}
		}
	}
	return entities
}

// loadOnlinePlayerEntities 使用一次玩家查询和一次宠物查询组装场景同屏摘要，不读取背包或完整战斗档案。
func (h *WorldHandler) loadOnlinePlayerEntities(ctx context.Context, selfPlayerID uint64, sceneID uint32) []protocol.EntityBrief {
	playerIDs := h.playerIDsInScene(sceneID, selfPlayerID)
	worldPlayers := h.loadPlayerEntities(ctx, playerIDs)
	result := make([]protocol.EntityBrief, 0, len(worldPlayers))
	for _, playerID := range playerIDs {
		if entity, exists := worldPlayers[playerID]; exists {
			result = append(result, entity)
		}
	}
	return result
}

// loadPlayerEntities 批量读取指定玩家及首只出战宠物的世界展示字段，不进入背包或完整战斗快照链路。
func (h *WorldHandler) loadPlayerEntities(ctx context.Context, playerIDs []uint64) map[uint64]protocol.EntityBrief {
	if len(playerIDs) == 0 || h.playerService == nil {
		return map[uint64]protocol.EntityBrief{}
	}
	summaries, err := h.playerService.ListWorldSummaries(ctx, playerIDs)
	if err != nil {
		return map[uint64]protocol.EntityBrief{}
	}
	followingPets := map[uint64]pet.WorldFollowingPet{}
	if h.petService != nil {
		followingPets, _ = h.petService.ListWorldFollowingPets(ctx, playerIDs)
	}
	result := make(map[uint64]protocol.EntityBrief, len(summaries))
	for _, summary := range summaries {
		entity := worldSummaryEntity(summary)
		if followingPet, exists := followingPets[summary.PlayerID]; exists {
			petBrief := toProtocolWorldFollowingPet(followingPet)
			if petBrief.PetUID != 0 && petBrief.SkinID != "" {
				entity.FollowingPet = &petBrief
			}
		}
		if h.relay != nil {
			state, err := h.worldService.LoadMovementState(ctx, summary.PlayerID)
			if err != nil {
				continue
			}
			entity = movementStateBrief(entity, state)
		}
		result[summary.PlayerID] = entity
	}
	return result
}

// syncPlayerSceneEntities 用一组批量查询同时完成“通知旧玩家”和“补齐新玩家视图”，避免重复读取同场景摘要。
func (h *WorldHandler) syncPlayerSceneEntities(ctx context.Context, conn packetSender, selfPlayerID uint64, sceneID uint32) {
	h.setPlayerScenePresence(selfPlayerID, sceneID, conn.ID())
	h.refreshSceneOnlineLease(selfPlayerID)
	if h.aoi != nil {
		h.ensureAOIEntry(ctx, selfPlayerID, sceneID, nil)
		return
	}
	for _, entity := range h.loadOnlinePlayerEntities(ctx, 0, sceneID) {
		packet, err := protocol.NewJSONPacket(protocol.CmdEntityEnterPush, 0, errcode.WSCodeSuccess, protocol.EntityEnterPush{
			SceneID: sceneID,
			Entity:  entity,
		})
		if err != nil {
			continue
		}
		if entity.PlayerID == selfPlayerID {
			h.sendPacketToScene(sceneID, selfPlayerID, packet)
			continue
		}
		_ = conn.SendPacket(packet)
	}
}

// enterPlayerScene 记录在线场景，并仅在首次进入或切换场景时向其他玩家广播实体进入。
func (h *WorldHandler) enterPlayerScene(ctx context.Context, playerID uint64, sceneID uint32, knownSnapshots ...[]protocol.EntityBrief) {
	owner := ""
	if h.sessionService != nil {
		if current, err := h.sessionService.GetByPlayerID(playerID); err == nil {
			owner = current.ConnID
		}
	}
	previousSceneID, existed, previousOwner := h.setPlayerScenePresence(playerID, sceneID, owner)
	replacedConnection := existed && owner != "" && previousOwner != owner
	if replacedConnection {
		// 新连接重新建立实体基线，避免 Redis 恢复后的较小场景代次被观察端永久当作旧包。
		if h.aoi != nil {
			relayPacket, _ := protocol.NewJSONPacket(protocol.CmdEntityLeavePush, 0, 0, protocol.EntityLeavePush{SceneID: previousSceneID, EntityID: playerID})
			h.publishSceneEvent(previousSceneID, playerID, relayPacket, previousOwner)
			h.aoi.remove(playerID)
		} else {
			h.broadcastEntityLeave(previousSceneID, playerID)
		}
	}
	if !existed || previousSceneID != sceneID || previousOwner != owner {
		h.refreshSceneOnlineLease(playerID)
	}
	if h.aoi != nil {
		var known []protocol.EntityBrief
		if len(knownSnapshots) > 0 {
			known = knownSnapshots[0]
		}
		h.ensureAOIEntry(ctx, playerID, sceneID, known)
		return
	}
	if existed && previousSceneID == sceneID && !replacedConnection {
		return
	}
	h.broadcastPlayerSceneEntry(ctx, playerID, sceneID)
}

// 进入通知只需要进入者的权威摘要和跟随宠物，避免读取整个场景后仅使用其中一条。
func (h *WorldHandler) broadcastPlayerSceneEntry(ctx context.Context, playerID uint64, sceneID uint32) {
	entity, exists := h.loadPlayerEntities(ctx, []uint64{playerID})[playerID]
	if !exists || entity.PlayerID == 0 {
		return
	}
	packet, err := protocol.NewJSONPacket(protocol.CmdEntityEnterPush, 0, errcode.WSCodeSuccess, protocol.EntityEnterPush{
		SceneID: sceneID,
		Entity:  entity,
	})
	if err == nil {
		h.sendPacketToScene(sceneID, playerID, packet)
	}
}

// movePlayerScenePresence 只更新在线索引并广播旧场景离开，不执行任何数据库查询。
func (h *WorldHandler) movePlayerScenePresence(playerID uint64, fromSceneID uint32, toSceneID uint32) {
	h.setPlayerScenePresence(playerID, toSceneID)
	if h.aoi != nil {
		relayPacket, _ := protocol.NewJSONPacket(protocol.CmdEntityLeavePush, 0, 0, protocol.EntityLeavePush{SceneID: fromSceneID, EntityID: playerID})
		h.publishSceneEvent(fromSceneID, playerID, relayPacket)
		h.aoi.remove(playerID)
		return
	}
	h.broadcastEntityLeave(fromSceneID, playerID)
}

// broadcastEntityMove 把服务端确认后的权威移动状态发给同场景其他玩家，发送失败不反向中断移动者连接。
// sceneVersion 来自移动者当前 Redis 场景代次；未装配移动状态仓储的兼容链路保留零值，由客户端按当前快照代次兼容。
// clientTick 是移动者本次采样的客户端单调时钟毫秒数，原样透传给观察端做快照插值；服务端生成的移动传零。
func (h *WorldHandler) broadcastEntityMove(sceneID uint32, sceneVersion uint32, playerID uint64, moveSeq uint32, fromPos world.Vec2i, toPos world.Vec2i, precisePos protocol.Vec2i, facing protocol.Vec2i, moving bool, speed uint32, serverTick int64, clientTick int64, sourceOwner ...string) {
	payload := protocol.EntityMovePush{
		SceneID:      sceneID,
		SceneVersion: sceneVersion,
		EntityID:     playerID,
		MoveSeq:      moveSeq,
		FromPos:      protocol.Vec2i{X: fromPos.X, Y: fromPos.Y},
		ToPos:        protocol.Vec2i{X: toPos.X, Y: toPos.Y},
		PrecisePos:   precisePos,
		Facing:       facing,
		Moving:       moving,
		Speed:        speed,
		ServerTick:   serverTick,
		ClientTick:   clientTick,
	}

	// 单实例 AOI 只在图内编码一次，关闭跨实例开关时不增加热路径 JSON 构造。
	if h.aoi != nil && h.relay == nil {
		h.aoi.move(payload)
		return
	}
	packet, err := protocol.NewJSONPacket(protocol.CmdEntityMovePush, 0, errcode.WSCodeSuccess, payload)
	if err != nil {
		return
	}
	// 发送者携带采样时的连接代次，不能在重连竞态中把旧输入误标成新连接事件。
	h.publishSceneEvent(sceneID, playerID, packet, sourceOwner...)
	if h.aoi != nil {
		h.aoi.move(payload)
		return
	}
	h.deliverScenePacket(sceneID, playerID, packet, &payload)
}

const movementPositionFixedScale int32 = world.MovementPositionFixedScale

// normalizePreciseMovementPosition 保留客户端上报的高精度表现坐标；旧客户端缺少该字段时才由整数格补齐。
func normalizePreciseMovementPosition(targetPos world.Vec2i, precisePos *protocol.Vec2i) protocol.Vec2i {
	if precisePos != nil {
		return *precisePos
	}
	return protocol.Vec2i{
		X: targetPos.X * movementPositionFixedScale,
		Y: targetPos.Y * movementPositionFixedScale,
	}
}

// normalizeMovementFacing 只接受四方向单位向量，旧客户端未提供时按本次整数格位移推导。
func normalizeMovementFacing(fromPos world.Vec2i, toPos world.Vec2i, facing *protocol.Vec2i) protocol.Vec2i {
	if facing != nil {
		if (facing.X == -1 || facing.X == 1) && facing.Y == 0 {
			return *facing
		}
		if (facing.Y == -1 || facing.Y == 1) && facing.X == 0 {
			return *facing
		}
	}
	offsetX := toPos.X - fromPos.X
	offsetY := toPos.Y - fromPos.Y
	if offsetX != 0 {
		if offsetX < 0 {
			return protocol.Vec2i{X: -1}
		}
		return protocol.Vec2i{X: 1}
	}
	if offsetY < 0 {
		return protocol.Vec2i{Y: -1}
	}
	return protocol.Vec2i{Y: 1}
}

// normalizeMovementState 保留新客户端明确上报的起停状态，旧客户端则按整数格是否变化兼容推导。
func normalizeMovementState(fromPos world.Vec2i, toPos world.Vec2i, moving *bool) bool {
	if moving != nil {
		return *moving
	}
	return fromPos != toPos
}

// broadcastEntityLeave 通知指定场景中的其他在线玩家移除目标角色。
func (h *WorldHandler) broadcastEntityLeave(sceneID uint32, playerID uint64) {
	packet, err := protocol.NewJSONPacket(protocol.CmdEntityLeavePush, 0, errcode.WSCodeSuccess, protocol.EntityLeavePush{
		SceneID:  sceneID,
		EntityID: playerID,
	})
	if err == nil {
		h.sendPacketToScene(sceneID, playerID, packet)
	}
}

// 仅向同场景玩家广播；生产连接只入队，不让慢连接的实际网络写入阻塞其他玩家。
func (h *WorldHandler) sendPacketToScene(sceneID uint32, excludedPlayerID uint64, packet *protocol.Packet) {
	h.sendScenePacket(sceneID, excludedPlayerID, packet, nil)
}

// 只有明确的移动广播提供合并描述；其他通知与业务数据仍按原 FIFO 保留。
func (h *WorldHandler) sendScenePacket(sceneID uint32, excludedPlayerID uint64, packet *protocol.Packet, movement *protocol.EntityMovePush) {
	h.publishSceneEvent(sceneID, excludedPlayerID, packet)
	h.deliverScenePacket(sceneID, excludedPlayerID, packet, movement)
}

// 仅本机投递，接收远端事件复用本入口，避免在实例之间循环发布。
func (h *WorldHandler) deliverScenePacket(sceneID uint32, excludedPlayerID uint64, packet *protocol.Packet, movement *protocol.EntityMovePush) {
	playerIDs := h.playerIDsInScene(sceneID, excludedPlayerID)
	telemetry.Default.Record("world.broadcast_recipients", "players", int64(len(playerIDs)), false)
	if len(playerIDs) == 0 {
		return
	}
	// 广播只编码一次；队列共享不可变字节，不在写协程中并发改写同一个协议包。
	encoded, err := protocol.EncodePacket(packet)
	if err != nil {
		return
	}
	for _, playerID := range playerIDs {
		conn := h.sessionService.ConnectionByPlayerID(playerID)
		if conn == nil {
			continue
		}
		if movement != nil {
			if queued, ok := conn.(interface {
				TryQueueMovementPacket([]byte, protocol.EntityMovePush) bool
			}); ok {
				queued.TryQueueMovementPacket(encoded, *movement)
				continue
			}
		}
		if queued, ok := conn.(interface{ TryQueueEncodedPacket([]byte) bool }); ok {
			queued.TryQueueEncodedPacket(encoded)
			continue
		}
		// 兼容没有队列能力的旧连接和测试桩，生产 Connection 始终使用有界队列。
		_ = conn.SendPacket(packet)
	}
}

// 同一次加锁完成正反索引与连接代次更新，返回原场景、登记状态和原连接，供进入通知判断。
// 索引只描述连接生命周期，不替代 Redis 移动状态或数据库持久化；零值 handler 也可安全登记。
func (h *WorldHandler) setPlayerScenePresence(playerID uint64, sceneID uint32, owner ...string) (uint32, bool, string) {
	h.presenceMu.Lock()
	defer h.presenceMu.Unlock()
	previousSceneID, existed := h.playerScenes[playerID]
	previousOwner := h.playerOwners[playerID]
	if existed && previousSceneID != sceneID {
		h.removeScenePlayerLocked(previousSceneID, playerID)
	}
	if h.playerScenes == nil {
		h.playerScenes = make(map[uint64]uint32)
	}
	if h.scenePlayers == nil {
		h.scenePlayers = make(map[uint32]map[uint64]struct{})
	}
	if h.scenePlayers[sceneID] == nil {
		h.scenePlayers[sceneID] = make(map[uint64]struct{})
	}
	if len(owner) > 0 {
		if h.playerOwners == nil {
			h.playerOwners = make(map[uint64]string)
		}
		h.playerOwners[playerID] = owner[0]
	}
	h.playerScenes[playerID] = sceneID
	h.scenePlayers[sceneID][playerID] = struct{}{}
	telemetry.Default.Record(fmt.Sprintf("world.scene_online.%d", sceneID), "players", int64(len(h.scenePlayers[sceneID])), false)
	return previousSceneID, existed, previousOwner
}

// 调用方必须持有 presenceMu 写锁；最后一名玩家离开后删除空桶，避免历史场景持续占用内存。
func (h *WorldHandler) removeScenePlayerLocked(sceneID uint32, playerID uint64) {
	players := h.scenePlayers[sceneID]
	delete(players, playerID)
	telemetry.Default.Record(fmt.Sprintf("world.scene_online.%d", sceneID), "players", int64(len(players)), false)
	if len(players) == 0 {
		delete(h.scenePlayers, sceneID)
	}
}

// playerIDsInScene 返回场景内玩家 ID 快照，避免发送网络包时长期持有在线索引锁。
func (h *WorldHandler) playerIDsInScene(sceneID uint32, excludedPlayerID uint64) []uint64 {
	h.presenceMu.RLock()
	defer h.presenceMu.RUnlock()
	players := h.scenePlayers[sceneID]
	result := make([]uint64, 0, len(players))
	for playerID := range players {
		if playerID != excludedPlayerID {
			result = append(result, playerID)
		}
	}
	return result
}

// playerEntity 把权威玩家档案和首只出战宠物转换成客户端远端世界表现摘要。
func (h *WorldHandler) playerEntity(ctx context.Context, profile *player.Profile) protocol.EntityBrief {
	entity := protocol.EntityBrief{
		EntityID:   profile.PlayerID,
		PlayerID:   profile.PlayerID,
		EntityType: 1,
		Pos:        protocol.Vec2i{X: profile.PosX, Y: profile.PosY},
		Name:       profile.Name,
		Level:      profile.Level,
		Exp:        profile.Exp,
		HP:         profile.HP,
		HPMax:      profile.HPMax,
		Vigor:      profile.Vigor,
		VigorMax:   profile.VigorMax,
		Spirit:     profile.Spirit,
		SpiritMax:  profile.SpiritMax,
		SkinID:     profile.SkinID,
	}
	return h.attachFollowingPet(ctx, entity)
}

// worldSummaryEntity 把数据库轻量玩家摘要转换为世界实体协议。
func worldSummaryEntity(summary player.WorldSummary) protocol.EntityBrief {
	return protocol.EntityBrief{
		EntityID:   summary.PlayerID,
		PlayerID:   summary.PlayerID,
		EntityType: 1,
		Pos:        protocol.Vec2i{X: summary.PosX, Y: summary.PosY},
		Name:       summary.Name,
		Level:      summary.Level,
		Exp:        summary.Exp,
		HP:         summary.HP,
		HPMax:      summary.HPMax,
		Vigor:      summary.Vigor,
		VigorMax:   summary.VigorMax,
		Spirit:     summary.Spirit,
		SpiritMax:  summary.SpiritMax,
		SkinID:     summary.SkinID,
	}
}

// attachFollowingPet 从持久化编队读取首只宠物，并补充世界展示需要的实例与形象信息。
func (h *WorldHandler) attachFollowingPet(ctx context.Context, entity protocol.EntityBrief) protocol.EntityBrief {
	if h.petService == nil || entity.PlayerID == 0 {
		return entity
	}
	lineup, err := h.petService.ListLineupSummaries(ctx, entity.PlayerID)
	if err != nil || len(lineup) == 0 {
		return entity
	}
	petBrief := toProtocolPetBrief(lineup[0], h.petService.ResolveSkinID)
	if petBrief.PetUID == 0 || petBrief.SkinID == "" {
		return entity
	}
	entity.FollowingPet = &petBrief
	return entity
}

// BroadcastPlayerEntityRefresh 在玩家编队变化后向同场景其他客户端刷新角色与跟随宠物摘要。
func (h *WorldHandler) BroadcastPlayerEntityRefresh(ctx context.Context, playerID uint64) {
	h.presenceMu.RLock()
	sceneID, exists := h.playerScenes[playerID]
	h.presenceMu.RUnlock()
	if !exists {
		return
	}
	profile, err := h.playerService.GetProfile(ctx, playerID)
	if err != nil {
		return
	}
	if h.aoi != nil {
		relayPacket, _ := protocol.NewJSONPacket(protocol.CmdEntityEnterPush, 0, 0, protocol.EntityEnterPush{SceneID: sceneID, Entity: h.playerEntity(ctx, profile)})
		h.publishSceneEvent(sceneID, playerID, relayPacket)
		h.aoi.refresh(playerID, h.playerEntity(ctx, profile))
		return
	}
	packet, err := protocol.NewJSONPacket(protocol.CmdEntityEnterPush, 0, errcode.WSCodeSuccess, protocol.EntityEnterPush{
		SceneID: sceneID,
		Entity:  h.playerEntity(ctx, profile),
	})
	if err == nil {
		h.sendPacketToScene(sceneID, playerID, packet)
	}
}

// HandleSceneTriggerAck 在客户端播放完服务端触发的场景剧情后落库剧情进度，并执行解锁 NPC / 接取任务等副作用。
func (h *WorldHandler) HandleSceneTriggerAck(conn packetSender, packet *protocol.Packet) error {
	var request protocol.SceneTriggerAckReq
	if err := protocol.UnmarshalBody(packet.Body, &request); err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeInvalidPacket, "invalid scene trigger ack body")
	}
	sess, err := h.sessionService.GetByConnID(conn.ID())
	if err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeSessionInvalid, "session invalid")
	}
	if h.storyService == nil {
		return h.sendSceneTriggerAck(conn, packet.Seq, false, "scene trigger unavailable", request.TriggerCode)
	}

	ctx := context.Background()
	questBefore := []quest.Summary{}
	if h.questService != nil {
		questBefore, _ = listQuestSummaries(ctx, h.questService, sess.PlayerID)
	}
	trigger, err := h.storyService.CompleteSceneTrigger(ctx, sess.PlayerID, request.TriggerCode)
	if err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeWorldMoveFailed, "complete scene trigger failed", err)
	}
	if trigger == nil {
		return h.sendSceneTriggerAck(conn, packet.Seq, false, "scene trigger not found", request.TriggerCode)
	}
	if h.questService != nil && trigger.EffectAcceptQuestID > 0 {
		_, err := h.questService.Accept(ctx, sess.PlayerID, trigger.EffectAcceptQuestID, 92001)
		if err != nil && !errors.Is(err, quest.ErrQuestLocked) {
			return sendError(conn, packet.Seq, errcode.WSCodeWorldMoveFailed, "accept scene trigger quest failed", err)
		}
	}
	if err := h.sendSceneTriggerAck(conn, packet.Seq, true, "scene trigger completed", request.TriggerCode); err != nil {
		return err
	}
	profile, err := h.playerService.GetProfile(ctx, sess.PlayerID)
	if err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodePlayerNotFound, "player not found")
	}
	if err := h.sendWorldResync(conn, profile.SceneID, world.Vec2i{X: profile.PosX, Y: profile.PosY}); err != nil {
		return err
	}
	if h.questService != nil {
		_ = pushQuestDiff(ctx, conn, h.questService, sess.PlayerID, questBefore)
	}
	return nil
}

func (h *WorldHandler) sendSceneTriggerAck(conn packetSender, seq uint32, accepted bool, reason string, triggerCode string) error {
	packet, err := protocol.NewJSONPacket(protocol.CmdSceneTriggerAckResp, seq, errcode.WSCodeSuccess, protocol.SceneTriggerAckResp{
		Accepted:    accepted,
		Reason:      reason,
		TriggerCode: triggerCode,
	})
	if err != nil {
		return err
	}
	return conn.SendPacket(packet)
}

func (h *WorldHandler) pushPendingSceneTrigger(ctx context.Context, conn packetSender, playerID uint64, sceneID uint32) error {
	if h.storyService == nil || conn == nil || playerID == 0 || sceneID == 0 {
		return nil
	}
	trigger, err := h.storyService.EvaluateSceneEntry(ctx, playerID, sceneID)
	if err != nil {
		return err
	}
	if trigger == nil {
		return nil
	}
	// 纯地图提示没有剧情动画和服务端副作用，首次进入时立即持久化一次性标记。
	// 这样即使客户端尚未关闭提示便重复同步世界，也不会再次收到同一地图提示。
	if isPromptOnlySceneTrigger(trigger) {
		completedTrigger, completeErr := h.storyService.CompleteSceneTrigger(ctx, playerID, trigger.TriggerCode)
		if completeErr != nil {
			return completeErr
		}
		if completedTrigger == nil {
			return nil
		}
		trigger = completedTrigger
	}
	packet, err := protocol.NewJSONPacket(protocol.CmdSceneTriggerPush, 0, errcode.WSCodeSuccess, protocol.SceneTriggerPush{
		TriggerCode:        trigger.TriggerCode,
		SceneID:            trigger.SceneID,
		ClientAnimationKey: trigger.ClientAnimationKey,
		PromptText:         trigger.PromptText,
		BlockMovement:      trigger.BlockMovement,
	})
	if err != nil {
		return err
	}
	return conn.SendPacket(packet)
}

// isPromptOnlySceneTrigger 判断触发器是否只是首次进图提示。
// 带动画、任务接取或剧情标记副作用的触发器仍必须等待客户端播放完成后 Ack，避免提前推进剧情。
func isPromptOnlySceneTrigger(trigger *storyprogress.SceneTrigger) bool {
	if trigger == nil || strings.TrimSpace(trigger.PromptText) == "" {
		return false
	}
	return strings.TrimSpace(trigger.ClientAnimationKey) == "" &&
		trigger.EffectAcceptQuestID == 0 &&
		len(trigger.EffectSetFlags) == 0
}

func toProtocolEntities(entities []world.Entity) []protocol.EntityBrief {
	if len(entities) == 0 {
		return []protocol.EntityBrief{}
	}
	result := make([]protocol.EntityBrief, 0, len(entities))
	for _, entity := range entities {
		result = append(result, protocol.EntityBrief{
			EntityID:   entity.EntityID,
			PlayerID:   entity.PlayerID,
			EntityType: entity.EntityType,
			Pos:        protocol.Vec2i{X: entity.Pos.X, Y: entity.Pos.Y},
			Dir:        entity.Dir,
			Speed:      entity.Speed,
			Name:       entity.Name,
		})
	}
	return result
}

func toProtocolLineup(lineup []pet.LineupPet, resolveSkinID func(petID uint32) string) []protocol.PetBrief {
	if len(lineup) == 0 {
		return []protocol.PetBrief{}
	}
	result := make([]protocol.PetBrief, 0, len(lineup))
	for _, lineupPet := range lineup {
		result = append(result, toProtocolPetBrief(lineupPet, resolveSkinID))
	}
	return result
}

// toProtocolPetBrief 统一转换宠物摘要，保证自身编队和远端跟随宠物使用同一协议口径。
func toProtocolPetBrief(lineupPet pet.LineupPet, resolveSkinID func(petID uint32) string) protocol.PetBrief {
	return protocol.PetBrief{
		PetUID:    lineupPet.PetUID,
		PetID:     lineupPet.PetID,
		Level:     lineupPet.Level,
		HP:        lineupPet.HP,
		HPMax:     lineupPet.HPMax,
		Spirit:    lineupPet.Spirit,
		SpiritMax: lineupPet.SpiritMax,
		SkinID:    resolveSkinID(lineupPet.PetID),
	}
}

// toProtocolWorldFollowingPet 转换世界同屏使用的跟随宠物轻量摘要。
func toProtocolWorldFollowingPet(value pet.WorldFollowingPet) protocol.PetBrief {
	return protocol.PetBrief{
		PetUID:    value.PetUID,
		PetID:     value.PetID,
		Name:      value.Name,
		Exp:       value.Exp,
		Level:     value.Level,
		HP:        value.HP,
		HPMax:     value.HPMax,
		Spirit:    value.Spirit,
		SpiritMax: value.SpiritMax,
		SkinID:    value.SkinID,
	}
}

func (h *WorldHandler) sendMoveRejectedWithResync(conn packetSender, seq uint32, moveSeq uint32, sceneID uint32, currentPos world.Vec2i, reason string) error {
	correctionPolicy := h.movementCorrectionPolicy()
	responsePacket, err := protocol.NewJSONPacket(protocol.CmdMoveIntentResp, seq, errcode.WSCodeSuccess, protocol.MoveIntentResp{
		Accepted:                 false,
		MoveSeq:                  moveSeq,
		SceneID:                  sceneID,
		CorrectedPos:             protocol.Vec2i{X: currentPos.X, Y: currentPos.Y},
		CorrectionIgnoreDistance: correctionPolicy.IgnoreDistanceMilli,
		CorrectionSnapDistance:   correctionPolicy.SnapDistanceMilli,
		Reason:                   reason,
	})
	if err != nil {
		return err
	}
	if err := conn.SendPacket(responsePacket); err != nil {
		return err
	}
	return h.sendWorldResync(conn, sceneID, currentPos)
}

// logSceneTransferTiming 输出一次切图关键路径分段耗时，便于区分数据库、Redis 和场景快照瓶颈。
// 注：profile 与 Redis 移动状态并行读取，load_ms 是两者合并后的等待时间，profile_ms/redis_load_ms 是各自的单次耗时。
func (h *WorldHandler) logSceneTransferTiming(playerID uint64, loadElapsed time.Duration, profileElapsed time.Duration, redisLoadElapsed time.Duration, redisReserveElapsed time.Duration, evaluateElapsed time.Duration, persistElapsed time.Duration, snapshotElapsed time.Duration, totalElapsed time.Duration) {
	log.Printf(
		"[SceneTransition][Server][Timing] player_id=%d load_ms=%d profile_ms=%d redis_load_ms=%d redis_reserve_ms=%d evaluate_ms=%d persist_ms=%d snapshot_send_ms=%d total_ms=%d",
		playerID, loadElapsed.Milliseconds(), profileElapsed.Milliseconds(), redisLoadElapsed.Milliseconds(), redisReserveElapsed.Milliseconds(), evaluateElapsed.Milliseconds(), persistElapsed.Milliseconds(), snapshotElapsed.Milliseconds(), totalElapsed.Milliseconds(),
	)
}

func (h *WorldHandler) sendWorldResync(conn packetSender, sceneID uint32, selfPos world.Vec2i) error {
	return h.sendWorldResyncWithOnlinePlayers(conn, sceneID, selfPos, true, 0)
}

// sendWorldResyncWithOnlinePlayers 推送权威场景快照；切图关键路径可先省略在线玩家，再通过实体进入推送补齐。
func (h *WorldHandler) sendWorldResyncWithOnlinePlayers(conn packetSender, sceneID uint32, selfPos world.Vec2i, includeOnlinePlayers bool, transferSeq uint32) error {
	startedAt := time.Now()
	sess, err := h.sessionService.GetByConnID(conn.ID())
	if err != nil {
		return sendError(conn, 0, errcode.WSCodeSessionInvalid, "session invalid")
	}

	ctx := context.Background()
	var (
		snapshot        *world.SceneSnapshot
		snapshotErr     error
		snapshotElapsed time.Duration
		wildEncounter   protocol.WildEncounterConfig
		wildErr         error
		wildElapsed     time.Duration
		onlineElapsed   time.Duration
	)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		t := time.Now()
		snapshot, snapshotErr = h.worldService.GetSceneSnapshot(ctx, sess.PlayerID, sceneID, selfPos)
		snapshotElapsed = time.Since(t)
	}()
	go func() {
		defer wg.Done()
		t := time.Now()
		wildEncounter, wildErr = h.loadWildEncounterConfig(ctx, sceneID)
		wildElapsed = time.Since(t)
	}()
	wg.Wait()

	if snapshotErr != nil {
		return sendError(conn, 0, errcode.WSCodeWorldMoveFailed, "load scene snapshot failed")
	}
	if wildErr != nil {
		return sendError(conn, 0, errcode.WSCodeWorldMoveFailed, "load wild encounter config failed")
	}

	nearbyEntities := toProtocolEntities(snapshot.NearbyEntities)
	if includeOnlinePlayers {
		t := time.Now()
		if h.aoi != nil {
			nearbyEntities = h.aoiWorldEntities(ctx, sess.PlayerID, snapshot.SceneID, selfPos, nearbyEntities)
		} else {
			nearbyEntities = h.appendOnlinePlayerEntities(ctx, sess.PlayerID, snapshot.SceneID, nearbyEntities)
		}
		onlineElapsed = time.Since(t)
	}
	if h.aoi != nil && !includeOnlinePlayers {
		staticEntities := make([]protocol.EntityBrief, 0, len(nearbyEntities))
		for _, entity := range nearbyEntities {
			if entity.EntityType != 1 {
				staticEntities = append(staticEntities, entity)
			}
		}
		nearbyEntities = staticEntities
	}
	packet, err := protocol.NewJSONPacket(protocol.CmdWorldResyncPush, 0, errcode.WSCodeSuccess, protocol.WorldResyncPush{
		TransferMoveSeq: transferSeq,
		SceneID:         snapshot.SceneID,
		SelfPos:         protocol.Vec2i{X: snapshot.SelfPos.X, Y: snapshot.SelfPos.Y},
		SceneVersion:    snapshot.SceneVersion,
		NearbyEntities:  nearbyEntities,
		WildEncounter:   wildEncounter,
	})
	if err != nil {
		return err
	}
	if err := conn.SendPacket(packet); err != nil {
		log.Printf("[SceneTransition][Server] WORLD_RESYNC_PUSH send failed player_id=%d scene=%d err=%v", sess.PlayerID, snapshot.SceneID, err)
		return err
	}
	log.Printf(
		"[SceneTransition][Server] WORLD_RESYNC_PUSH sent player_id=%d scene=%d pos=(%d,%d) entities=%d include_online=%t snapshot_ms=%d wild_ms=%d online_ms=%d total_ms=%d",
		sess.PlayerID, snapshot.SceneID, snapshot.SelfPos.X, snapshot.SelfPos.Y, len(nearbyEntities), includeOnlinePlayers, snapshotElapsed.Milliseconds(), wildElapsed.Milliseconds(), onlineElapsed.Milliseconds(), time.Since(startedAt).Milliseconds(),
	)
	return nil
}

func (h *WorldHandler) loadWildEncounterConfig(ctx context.Context, sceneID uint32) (protocol.WildEncounterConfig, error) {
	if h.monsterService == nil || sceneID == 0 {
		return protocol.WildEncounterConfig{SceneID: sceneID}, nil
	}
	config, err := h.monsterService.BuildWildEncounterConfig(ctx, sceneID)
	if err != nil {
		return protocol.WildEncounterConfig{}, err
	}
	return toProtocolWildEncounterConfig(config), nil
}

func toProtocolWildEncounterConfig(config *monster.RuntimeWildEncounterConfig) protocol.WildEncounterConfig {
	if config == nil {
		return protocol.WildEncounterConfig{}
	}
	spawnMonsterIDs := append([]uint32{}, config.SpawnMonsterIDs...)
	targets := make([]protocol.WildEncounterTarget, 0, len(config.Targets))
	for _, target := range config.Targets {
		targets = append(targets, protocol.WildEncounterTarget{
			MonsterID:   target.MonsterID,
			MonsterName: target.MonsterName,
			SkinID:      target.SkinID,
		})
	}
	return protocol.WildEncounterConfig{
		Enabled:         config.Enabled,
		SceneID:         config.SceneID,
		EncounterRate:   config.EncounterRate,
		SpawnMonsterIDs: spawnMonsterIDs,
		Targets:         targets,
	}
}

// 重连已经绑定新连接时跳过迟到的旧断线回调；代次清理同时由 Redis ConnID 比较保护。
func (h *WorldHandler) HandleOfflineSession(playerID uint64) {
	if h.sessionService != nil {
		if current, err := h.sessionService.GetByPlayerID(playerID); err == nil && current.Conn != nil {
			return
		}
	}
	h.HandleSessionDisconnect(playerID)
}

// 复用现有心跳刷新在线租约，不增加客户端请求；短时失败由下一次心跳恢复，租约到期会自动排除。
func (h *WorldHandler) refreshSceneOnlineLease(playerID uint64) {
	if h.worldService == nil || h.sessionService == nil {
		return
	}
	h.presenceMu.RLock()
	scene, exists := h.playerScenes[playerID]
	owner := h.playerOwners[playerID]
	h.presenceMu.RUnlock()
	if !exists {
		return
	}
	current, err := h.sessionService.GetByPlayerID(playerID)
	if err != nil || current.Conn == nil || current.ConnID != owner {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := h.worldService.MarkSceneOnline(ctx, playerID, scene, current.ID, current.ConnID, h.sessionService.HeartbeatTimeout()); err != nil {
		log.Printf("mark scene online player_id=%d: %v", playerID, err)
	}
}
