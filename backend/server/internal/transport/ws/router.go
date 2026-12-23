package wstransport

import (
	"context"
	"log"
	"strconv"
	"time"

	"pocket-pet-remake/server/internal/module/session"
	"pocket-pet-remake/server/internal/platform/errcode"
	"pocket-pet-remake/server/internal/platform/telemetry"
	"pocket-pet-remake/server/internal/protocol"
)

type Router struct {
	authHandler      *AuthHandler
	worldHandler     *WorldHandler
	petHandler       *PetHandler
	playerHandler    *PlayerHandler
	equipmentHandler *EquipmentHandler
	battleHandler    *BattleHandler
	bagHandler       *BagHandler
	questHandler     *QuestHandler
	sessionService   *session.Service
}

func NewRouter(authHandler *AuthHandler, worldHandler *WorldHandler, petHandler *PetHandler, playerHandler *PlayerHandler, equipmentHandler *EquipmentHandler, battleHandler *BattleHandler, bagHandler *BagHandler, questHandler *QuestHandler, sessionService *session.Service) *Router {
	if petHandler != nil {
		petHandler.SetWorldHandler(worldHandler)
	}
	return &Router{
		authHandler:      authHandler,
		worldHandler:     worldHandler,
		petHandler:       petHandler,
		playerHandler:    playerHandler,
		equipmentHandler: equipmentHandler,
		battleHandler:    battleHandler,
		bagHandler:       bagHandler,
		questHandler:     questHandler,
		sessionService:   sessionService,
	}
}

func (r *Router) Handle(conn packetSender, raw []byte) error {
	packet, err := protocol.DecodePacket(raw)
	if err != nil {
		return sendError(conn, 0, errcode.WSCodeInvalidPacket, "invalid packet")
	}

	return r.handlePacket(conn, packet)
}

// 复用接收阶段已校验的消息，避免合并移动上报时重复校验整包。
func (r *Router) handlePacket(conn packetSender, packet *protocol.Packet) (handleErr error) {
	handledAt := time.Now()
	defer func() {
		telemetry.Duration("ws.handler", time.Since(handledAt), handleErr != nil)
		if isTimedWSRequest(packet.Cmd) {
			telemetry.Duration("ws.cmd."+strconv.Itoa(int(packet.Cmd)), time.Since(handledAt), handleErr != nil)
		}
	}()

	if isTimedWSRequest(packet.Cmd) {
		startedAt := time.Now()
		defer func() {
			logSlowWSRequest(log.Default(), conn.ID(), packet.Cmd, packet.Seq, protocol.HeaderSize+len(packet.Body), time.Since(startedAt))
		}()
	}

	switch packet.Cmd {
	case protocol.CmdWSAuthReq:
		return r.authHandler.Handle(conn, packet)
	case protocol.CmdHeartbeatReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		recordClientRequestTimings(packet.Body)
		_, err := r.sessionService.Touch(conn.ID())
		if err != nil {
			return sendError(conn, packet.Seq, errcode.WSCodeSessionInvalid, "session invalid")
		}
		responsePacket, err := protocol.NewJSONPacket(protocol.CmdHeartbeatResp, packet.Seq, errcode.WSCodeSuccess, protocol.HeartbeatResp{
			ServerTimeMS: time.Now().UnixMilli(),
		})
		if err != nil {
			return err
		}
		if err := conn.SendPacket(responsePacket); err != nil {
			return err
		}
		if r.worldHandler != nil {
			if current, err := r.sessionService.GetByConnID(conn.ID()); err == nil {
				r.worldHandler.refreshSceneOnlineLease(current.PlayerID)
			}
		}
		if r.battleHandler != nil {
			return r.battleHandler.HandleBattleHeartbeat(conn)
		}
		return nil
	case protocol.CmdEnterWorldReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.worldHandler.HandleEnterWorld(conn, packet)
	case protocol.CmdReconnectReq:
		if r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "connection already authenticated")
		}
		return r.handleReconnect(conn, packet)
	case protocol.CmdMoveIntentReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.worldHandler.HandleMoveIntent(conn, packet)
	case protocol.CmdSceneTriggerAckReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.worldHandler.HandleSceneTriggerAck(conn, packet)
	case protocol.CmdInteractReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.battleHandler.HandleInteract(conn, packet)
	case protocol.CmdNPCActionReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.battleHandler.HandleNPCAction(conn, packet)
	case protocol.CmdNPCMenuReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.battleHandler.HandleNPCMenu(conn, packet)
	case protocol.CmdNPCMenuBatchReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.battleHandler.HandleNPCMenuBatch(conn, packet)
	case protocol.CmdNPCDialogueNextReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.battleHandler.HandleNPCDialogueNext(conn, packet)
	case protocol.CmdNPCDialogueChooseReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.battleHandler.HandleNPCDialogueChoose(conn, packet)
	case protocol.CmdPetListReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.petHandler.HandlePetList(conn, packet)
	case protocol.CmdPetLineupSetReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.petHandler.HandleLineupSet(conn, packet)
	case protocol.CmdPetAllocateAttrReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.petHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "pet handler unavailable")
		}
		return r.petHandler.HandleAllocateAttr(conn, packet)
	case protocol.CmdPetArtifactEquipReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.petHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "pet handler unavailable")
		}
		return r.petHandler.HandleArtifactEquip(conn, packet)
	case protocol.CmdPetArtifactUnequipReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.petHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "pet handler unavailable")
		}
		return r.petHandler.HandleArtifactUnequip(conn, packet)
	case protocol.CmdPetSkillDetailReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.petHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "pet handler unavailable")
		}
		return r.petHandler.HandleSkillDetail(conn, packet)
	case protocol.CmdBagListReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleBagList(conn, packet)
	case protocol.CmdUseItemReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleUseItem(conn, packet)
	case protocol.CmdDropItemReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleDropItem(conn, packet)
	case protocol.CmdContainerListReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleContainerList(conn, packet)
	case protocol.CmdBagToWarehouseReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleBagToWarehouse(conn, packet)
	case protocol.CmdWarehouseToBagReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleWarehouseToBag(conn, packet)
	case protocol.CmdContainerSortReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleContainerSort(conn, packet)
	case protocol.CmdContainerMoveReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleContainerMove(conn, packet)
	case protocol.CmdWalletQueryReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleWalletQuery(conn, packet)
	case protocol.CmdBuyItemReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleBuyItem(conn, packet)
	case protocol.CmdSellItemReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.bagHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "bag handler unavailable")
		}
		return r.bagHandler.HandleSellItem(conn, packet)
	case protocol.CmdWildEncounterReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.battleHandler.HandleWildEncounter(conn, packet)
	case protocol.CmdPlayerAllocateAttrReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.playerHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "player handler unavailable")
		}
		return r.playerHandler.HandleAllocateAttr(conn, packet)
	case protocol.CmdPlayerProfileReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.playerHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "player handler unavailable")
		}
		return r.playerHandler.HandleProfile(conn, packet)
	case protocol.CmdPlayerEquipmentListReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.equipmentHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "equipment handler unavailable")
		}
		return r.equipmentHandler.HandleList(conn, packet)
	case protocol.CmdPlayerEquipReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.equipmentHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "equipment handler unavailable")
		}
		return r.equipmentHandler.HandleEquip(conn, packet)
	case protocol.CmdPlayerUnequipReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.equipmentHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "equipment handler unavailable")
		}
		return r.equipmentHandler.HandleUnequip(conn, packet)
	case protocol.CmdPlayerEquipmentEnhanceReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.equipmentHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "equipment handler unavailable")
		}
		return r.equipmentHandler.HandleEnhance(conn, packet)
	case protocol.CmdPlayerEquipmentRepairReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		if r.equipmentHandler == nil {
			return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "equipment handler unavailable")
		}
		return r.equipmentHandler.HandleRepair(conn, packet)
	case protocol.CmdBattleActionReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.battleHandler.HandleBattleAction(conn, packet)
	case protocol.CmdPVPChallengeReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.battleHandler.HandlePVPChallenge(conn, packet)
	case protocol.CmdPVPChallengeReplyReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.battleHandler.HandlePVPChallengeReply(conn, packet)
	case protocol.CmdQuestListReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.questHandler.HandleQuestList(conn, packet)
	case protocol.CmdQuestAcceptReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.questHandler.HandleQuestAccept(conn, packet)
	case protocol.CmdQuestSubmitReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.questHandler.HandleQuestSubmit(conn, packet)
	case protocol.CmdQuestTrackReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.questHandler.HandleQuestTrack(conn, packet)
	case protocol.CmdQuestAbandonReq:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return r.questHandler.HandleQuestAbandon(conn, packet)
	default:
		if !r.sessionService.IsAuthenticated(conn.ID()) {
			return sendError(conn, packet.Seq, errcode.WSCodeUnauthorized, "unauthorized")
		}
		return sendError(conn, packet.Seq, errcode.WSCodeUnsupportedCmd, "unsupported command")
	}
}

func (r *Router) handleReconnect(conn packetSender, packet *protocol.Packet) error {
	var request protocol.ReconnectReq
	if err := protocol.UnmarshalBody(packet.Body, &request); err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeInvalidPacket, "invalid reconnect body")
	}
	logBattlePacket("req", conn.ID(), 0, protocol.CmdReconnectReq, packet.Seq, request)
	sess, err := r.sessionService.Reconnect(request.ReconnectToken, conn)
	if err != nil {
		return sendError(conn, packet.Seq, errcode.WSCodeSessionInvalid, "reconnect token invalid")
	}

	var worldSnapshot *protocol.EnterWorldResp
	if r.worldHandler != nil {
		worldSnapshot, err = r.worldHandler.BuildReconnectWorldSnapshot(context.Background(), sess)
		if err != nil {
			return sendError(conn, packet.Seq, errcode.WSCodeWorldEnterFailed, "load reconnect world snapshot failed")
		}
	}
	var battleStart *protocol.BattleStartPush
	var battleState *protocol.BattleStatePush
	var battleResult *protocol.BattleResultPush
	var battleReplayStates []protocol.BattleStatePush
	if r.battleHandler != nil {
		battleStart, battleState, battleResult, battleReplayStates, err = r.battleHandler.BuildReconnectSnapshot(context.Background(), sess.PlayerID, request.BattleID, request.LastFrame)
		if err != nil {
			return sendError(conn, packet.Seq, errcode.WSCodeBattleStartFailed, "load reconnect battle snapshot failed")
		}
	}
	var activeDialogue *protocol.ActiveDialogue
	if r.battleHandler != nil {
		activeDialogue, err = r.battleHandler.BuildActiveDialogueReconnect(context.Background(), sess.PlayerID)
		if err != nil {
			return sendError(conn, packet.Seq, errcode.WSCodeWorldEnterFailed, "load reconnect dialogue snapshot failed")
		}
	}

	reconnectResp := protocol.ReconnectResp{
		PlayerID:           sess.PlayerID,
		SessionID:          sess.ID,
		ReconnectToken:     sess.ReconnectToken,
		HeartbeatSec:       uint32(r.sessionService.HeartbeatInterval() / time.Second),
		ServerTimeMS:       time.Now().UnixMilli(),
		World:              worldSnapshot,
		BattleStart:        battleStart,
		BattleState:        battleState,
		BattleResult:       battleResult,
		BattleReplayStates: battleReplayStates,
		ActiveDialogue:     activeDialogue,
	}
	logBattlePacket("resp", conn.ID(), sess.PlayerID, protocol.CmdReconnectResp, packet.Seq, reconnectResp)
	responsePacket, err := protocol.NewJSONPacket(protocol.CmdReconnectResp, packet.Seq, errcode.WSCodeSuccess, reconnectResp)
	if err != nil {
		return err
	}
	if err := conn.SendPacket(responsePacket); err != nil {
		return err
	}
	if r.worldHandler != nil && worldSnapshot != nil {
		r.worldHandler.enterPlayerScene(context.Background(), sess.PlayerID, worldSnapshot.SceneID, worldSnapshot.NearbyEntities)
	}
	return nil
}

func sendError(conn packetSender, seq uint32, code uint32, message string, causes ...error) error {
	packet, err := protocol.NewJSONPacket(protocol.CmdErrorPush, seq, code, protocol.ErrorPush{
		Code: code,
		Msg:  message,
	})
	if err != nil {
		log.Printf("[ws-error] conn_id=%s seq=%d code=%d msg=%s packet_err=%v", conn.ID(), seq, code, message, err)
		return err
	}
	if len(causes) > 0 && causes[0] != nil {
		log.Printf("[ws-error] conn_id=%s seq=%d code=%d msg=%s cause=%v", conn.ID(), seq, code, message, causes[0])
	} else {
		log.Printf("[ws-error] conn_id=%s seq=%d code=%d msg=%s", conn.ID(), seq, code, message)
	}
	return conn.SendPacket(packet)
}

// 忽略不合规诊断但不影响心跳原行为；原始样本用于求分位，不聚合各客户端的 P95。
func recordClientRequestTimings(body []byte) {
	var heartbeat protocol.HeartbeatReq
	if protocol.UnmarshalBody(body, &heartbeat) != nil {
		return
	}
	for _, sample := range heartbeat.RequestTimings[:min(32, len(heartbeat.RequestTimings))] {
		if !isTimedWSRequest(sample.Cmd) || sample.TotalUS < 0 || sample.TotalUS > 30000000 || sample.ResponseUS < 0 || sample.DispatchUS < 0 || sample.ResponseUS > sample.TotalUS || sample.DispatchUS > sample.TotalUS || sample.ResponseUS+sample.DispatchUS != sample.TotalUS {
			continue
		}
		command := strconv.Itoa(int(sample.Cmd))
		if sample.TimedOut {
			if !sample.Succeeded {
				telemetry.Default.Record("client.timeout."+command, "events", 1, true)
			}
			continue
		}
		telemetry.Default.Record("client.total."+command, "us", sample.TotalUS, !sample.Succeeded)
		telemetry.Default.Record("client.response."+command, "us", sample.ResponseUS, !sample.Succeeded)
		telemetry.Default.Record("client.dispatch."+command, "us", sample.DispatchUS, !sample.Succeeded)
	}
}
