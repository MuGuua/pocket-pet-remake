extends Node

# 应用启动编排完成后向外广播。
signal bootstrapped
# HTTP 登录成功后向外广播完整响应。
signal login_succeeded(response: Dictionary)
# HTTP 登录失败后向外广播错误信息。
signal login_failed(message: String)
# WebSocket 鉴权成功后向外广播会话载荷。
signal session_authenticated(payload: Dictionary)
# 收到通用提示信息后向外广播提示文本。
signal notice_received(message: String)
# 收到服务端 ERROR_PUSH 后向外广播，供主场景弹出信息模态。
signal server_error_received(error_code: int, message: String)
# 收到强制下线信息后向外广播原因。
signal kicked(reason: String)
# 断线重连状态发生变化后向外广播。
signal reconnect_state_changed(in_progress: bool)
# 收到服务端请求结果或关键推送后向外广播统一日志文本。
signal server_result_logged(message: String)
# 由 App 发起的请求收到成功/失败回包后向外广播，供带 loading 的 UI 等待完成。
signal request_finished(request_cmd: int, seq: int, succeeded: bool, response_cmd: int, payload: Dictionary)

# 默认演示账号名。
const DEFAULT_ACCOUNT: String = "demo"
# 默认演示账号密码。
const DEFAULT_PASSWORD: String = "demo123"
# 默认战斗动作使用的技能标识。
const DEFAULT_BATTLE_SKILL_ID: int = 1001
# 普攻固定绑定的 slash.tres 视觉资源标识。
const DEFAULT_BATTLE_SKILL_VISUAL_ID: String = "slash"
## 是否打印背包完整 JSON 载荷；默认关闭，避免 BAG_LIST_RESP 物品较多时刷爆 Godot 输出窗口。
const ENABLE_VERBOSE_BAG_PAYLOAD_LOGS: bool = false

## 每类诊断最多保留最近 64 次；等待中的诊断最多 128 条，不保留请求载荷。
const REQUEST_TIMING_SAMPLE_LIMIT: int = 64
const REQUEST_TIMING_PENDING_LIMIT: int = 128
## 30 秒以上的回包不进入近期耗时分布；该期限不改变业务请求的等待规则。
const REQUEST_TIMING_EXPIRY_US: int = 30000000
## 仅诊断的发送时间表，按真实 seq 关联，不参与业务请求完成判断。
var _request_timing_pending: Dictionary = {}
## 按请求命令保存有界耗时样本，单位为单调时钟微秒。
var _request_timing_samples: Dictionary = {}
## 仅待上报的诊断样本，最多 32 条；随既有心跳发送，不保存请求载荷或身份标识。
var _request_timing_upload: Array[Dictionary] = []


# 标记当前单例是否已经完成初始化绑定。
var _bootstrapped: bool = false
# 生成战斗类操作标识时使用的自增计数器。
var _next_battle_op_id: int = 1
## 登录页退出或切服时递增，取消旧协程的后续建连与令牌写入。
var _login_generation: int = 0
## 仅首次登录期间接管连接失败事件，进入游戏后的重连沿用原会话流程。
var _ws_login_running: bool = false
## 当前已发出的鉴权序号，零表示令牌尚未发送。
var _login_auth_seq: int = 0
## 当前轮次的失败原因，供登录协程统一处理断开、超时和鉴权错误。
var _login_ws_error: String = ""

# 标记当前是否正在尝试断线重连。
var _reconnect_in_progress: bool = false
# 记录当前仍在等待回包的请求序列号与命令号映射，供加载态 UI 做精确匹配。
var _pending_request_cmds_by_seq: Dictionary = {}
# 同一个请求命令可能并发发送，因此还要保留按命令分组的序列队列。
var _pending_request_seqs_by_cmd: Dictionary = {}

# 让应用单例在运行期间持续参与帧循环。
func _ready() -> void:
    process_mode = Node.PROCESS_MODE_ALWAYS

# 初始化应用层事件编排，并注册全局协议入口。
func bootstrap() -> void:
    if _bootstrapped:
        return

    _bootstrapped = true
    NetClient.dev_message_received.connect(_on_dev_message_received)
    NetClient.websocket_opened.connect(_on_websocket_opened)
    NetClient.websocket_closed.connect(_on_websocket_closed)
    MessageRouter.register_handler(CommandIds.WS_AUTH_RESP, Callable(self, "_on_ws_auth_response"))
    MessageRouter.register_handler(CommandIds.RECONNECT_RESP, Callable(self, "_on_reconnect_response"))
    MessageRouter.register_handler(CommandIds.HEARTBEAT_RESP, Callable(self, "_on_heartbeat_response"))
    MessageRouter.register_handler(CommandIds.FORCE_OFFLINE_PUSH, Callable(self, "_on_force_offline_push"))
    MessageRouter.register_handler(CommandIds.ERROR_PUSH, Callable(self, "_on_error_push"))
    MessageRouter.register_handler(CommandIds.NOTICE_PUSH, Callable(self, "_on_notice_push"))
    MessageRouter.register_handler(CommandIds.KICKOUT_PUSH, Callable(self, "_on_kickout_push"))
    bootstrapped.emit()

## 统一广播需要确认提示框展示的错误，普通成功或状态提示仍使用 notice_received。
## message 是需要展示给玩家的错误正文；error_code 是服务端错误码，客户端本地错误使用 0。
func show_error(message: String, error_code: int = 0) -> void:
    var display_message: String = message.strip_edges()
    if display_message.is_empty():
        return
    server_error_received.emit(error_code, display_message)

# 执行 HTTP 登录流程，并把成功结果写入全局会话状态。
func login(account: String, password: String) -> Dictionary:
    # 等待 HTTP 登录接口返回完整响应。
    var response: Dictionary = await HttpClient.login(account, password)
    _emit_server_result_log(0, _format_http_result_log("/api/v1/auth/login", response))
    # 读取当前 HTTP 响应状态码。
    var code: int = int(response.get("code", 0))
    if code != 200:
        login_failed.emit(str(response.get("msg", "login failed")))
        return response

    var data_variant: Variant = response.get("data", {})
    # 提取登录成功返回的数据体。
    var data: Dictionary = data_variant if data_variant is Dictionary else {}
    # 规范化登录结果数据体为字典结构。
    GameState.store_login_result(data)
    login_succeeded.emit(response)
    return response

# 执行 HTTP 注册流程，并返回服务端创建的新角色摘要。
func register_account(account: String, password: String, gender: String) -> Dictionary:
    var response: Dictionary = await HttpClient.register_account(account, password, gender)
    _emit_server_result_log(0, _format_http_result_log("/api/v1/auth/register", response))
    return response

func login_with_demo_account() -> Dictionary:
# 使用预设演示账号执行登录流程。
    return await login(DEFAULT_ACCOUNT, DEFAULT_PASSWORD)

## 登录页用该状态避免中途关闭遮罩或重复处理连接错误。
func is_ws_login_running() -> bool:
    return _ws_login_running

## 结束未完成的鉴权并移除挂起序号，已成功建立的游戏会话由原流程接管。
func cancel_ws_login() -> void:
    _login_generation += 1
    if _ws_login_running:
        _discard_login_attempt()
        _ws_login_running = false

## 释放本轮失败连接和请求记录，保留后续重试需要的 HTTP 登录信息。
func _discard_login_attempt() -> void:
    if _login_auth_seq > 0:
        _consume_pending_request(CommandIds.WS_AUTH_REQ, _login_auth_seq)
        _login_auth_seq = 0
    NetClient.discard_login_connection()

## 每轮包含建连和鉴权，失败等待一秒，返回空字符串表示成功或已取消。
## 凭据只在本次协程内使用，鉴权发出后下轮必须换取新的一次性令牌。
func login_websocket(account: String, password: String) -> String:
    if _ws_login_running:
        return ""
    _ws_login_running = true
    ## 本次登录所属的环境和页面代次。
    var generation: int = _login_generation
    ## 只有发送过鉴权才可能消耗令牌。
    var renew_token: bool = false
    for attempt: int in range(HttpClient.LOGIN_MAX_ATTEMPTS):
        if attempt > 0:
            await get_tree().create_timer(HttpClient.LOGIN_RETRY_SECONDS, true, false, true).timeout
            if generation != _login_generation:
                return ""
        if renew_token:
            ## 换票失败也计入当前轮次，避免嵌套三次 HTTP 重试。
            var response: Dictionary = await HttpClient.login(account, password, 1)
            if generation != _login_generation:
                return ""
            if int(response.get("code", 0)) != 200:
                _login_ws_error = str(response.get("msg", "获取登录令牌失败"))
                continue
            GameState.store_login_result(response["data"])
            renew_token = false
        _login_ws_error = ""
        ## 建连与鉴权共用一次超时，使用单调时钟避免系统时间变化。
        var deadline: int = Time.get_ticks_msec() + int(HttpClient.LOGIN_TIMEOUT_SECONDS * 1000)
        var err: int = connect_ws()
        if err != OK:
            _login_ws_error = "实时连接失败，%s" % error_string(err)
        while _login_ws_error.is_empty():
            await get_tree().process_frame
            if generation != _login_generation or not _ws_login_running:
                return ""
            if Time.get_ticks_msec() >= deadline:
                _login_ws_error = "实时鉴权超时" if _login_auth_seq > 0 else "实时连接超时"
        renew_token = _login_auth_seq > 0
        _discard_login_attempt()
    _ws_login_running = false
    return _login_ws_error

func connect_ws() -> int:
# 发起到服务端的 WebSocket 连接。
    return NetClient.connect_to_server()

func authenticate_ws() -> void:
# 使用当前保存的 `ws_token` 发起实时连接鉴权。
    if _reconnect_in_progress and not GameState.reconnect_token.is_empty():
        _send_command(
            CommandIds.RECONNECT_REQ,
            {
                "reconnect_token": GameState.reconnect_token,
                "battle_id": int(GameState.battle_state.get("battle_id", 0)),
                "last_frame": int(GameState.battle_state.get("frame", GameState.battle_state.get("battle_version", 0))),
            }
        )
        return
    if GameState.ws_token.is_empty():
        push_warning("Missing ws_token. Login before websocket auth.")
        return


    ## 记录鉴权请求序号，服务端错误推送携带同一序号。
    var auth_seq: int = _send_command(
        CommandIds.WS_AUTH_REQ,
        {
            "ws_token": GameState.ws_token,
            "client_version": "godot-4.5-dev",
        }
    )

    if _ws_login_running:
        _login_auth_seq = auth_seq
        if auth_seq == 0:
            _login_ws_error = "实时鉴权请求发送失败"

# 请求进入当前服务端权威世界场景。
func enter_world() -> int:
    return _send_command(CommandIds.ENTER_WORLD_REQ, {})

## 人物状态面板打开时只拉取人物权威属性，不重新进入世界，也不加载背包、钱包、宠物或任务。
func refresh_player_status() -> int:
    return _send_command(CommandIds.PLAYER_PROFILE_REQ, {})

## 刷新宠物摘要；打开面板可合并所选宠物详情，普通 HUD 刷新保持轻量请求。
## include_selected_detail 控制是否合并详情；selected_pet_uid 是优先选择的自有宠物标识。
func request_pet_list(include_selected_detail: bool = false, selected_pet_uid: int = 0) -> int:
    var payload: Dictionary = {}
    if include_selected_detail:
        payload["include_selected_detail"] = true
        payload["selected_pet_uid"] = maxi(selected_pet_uid, 0)
    return _send_command(CommandIds.PET_LIST_REQ, payload)

# 提交玩家属性点分配请求。
func request_allocate_attr_points(strength: int = 0, vitality: int = 0, agility: int = 0, mind: int = 0) -> int:
    return _send_command(
        CommandIds.PLAYER_ALLOCATE_ATTR_REQ,
        {
            "strength": strength,
            "vitality": vitality,
            "agility": agility,
            "mind": mind,
        }
    )

# 提交单只宠物的自由属性点分配请求。
func request_pet_allocate_attr_points(
    pet_uid: int,
    hp: int = 0,
    atk: int = 0,
    spd: int = 0,
    mana: int = 0,
    def_value: int = 0
) -> int:
    return _send_command(
        CommandIds.PET_ALLOCATE_ATTR_REQ,
        {
            "pet_uid": pet_uid,
            "hp": hp,
            "atk": atk,
            "spd": spd,
            "mana": mana,
            "def": def_value,
        }
    )

# 提交完整编队宠物唯一标识列表。
func set_pet_lineup(pet_uids: Array[int]) -> void:
    _send_command(
        CommandIds.PET_LINEUP_SET_REQ,
        {
            "op_id": _take_battle_op_id(),
            "pet_uids": pet_uids,
        }
    )

# 拉取单只宠物完整属性和技能分槽（含法宝技 skill_id）。
func request_pet_skill_detail(pet_uid: int) -> int:
    return _send_command(
        CommandIds.PET_SKILL_DETAIL_REQ,
        {
            "pet_uid": pet_uid,
        }
    )

# 从背包装备法宝到宠物指定法宝槽。
func request_pet_artifact_equip(pet_uid: int, slot_index: int, bag_slot_index: int) -> int:
    return _send_command(
        CommandIds.PET_ARTIFACT_EQUIP_REQ,
        {
            "pet_uid": pet_uid,
            "slot_index": slot_index,
            "container_type": "bag",
            "bag_slot_index": bag_slot_index,
        }
    )

# 卸下宠物指定法宝槽上的技能。
func request_pet_artifact_unequip(pet_uid: int, slot_index: int) -> int:
    return _send_command(
        CommandIds.PET_ARTIFACT_UNEQUIP_REQ,
        {
            "pet_uid": pet_uid,
            "slot_index": slot_index,
        }
    )

# 拉取当前人物已佩戴装备列表。
func request_player_equipment_list() -> int:
    return _send_command(CommandIds.PLAYER_EQUIPMENT_LIST_REQ, {})

# 从背包指定格子佩戴人物装备。
func request_player_equip(bag_slot_index: int, container_type: String = "bag") -> int:
    return _send_command(
        CommandIds.PLAYER_EQUIP_REQ,
        {
            "container_type": container_type,
            "bag_slot_index": bag_slot_index,
        }
    )

# 卸下人物指定槽位装备。
func request_player_unequip(equip_slot: String, container_type: String = "bag") -> int:
    return _send_command(
        CommandIds.PLAYER_UNEQUIP_REQ,
        {
            "equip_slot": equip_slot,
            "container_type": container_type,
        }
    )

# 强化指定 item_uid 的人物装备实例；cost_item_id 为玩家选中的强化材料。
func request_player_equipment_enhance(item_uid: String, cost_item_id: int = 0) -> int:
    var payload: Dictionary = {
        "item_uid": item_uid,
    }
    if cost_item_id > 0:
        payload["cost_item_id"] = cost_item_id
    return _send_command(
        CommandIds.PLAYER_EQUIPMENT_ENHANCE_REQ,
        payload
    )

# 修复指定 item_uid 的损坏人物装备实例。
func request_player_equipment_repair(item_uid: String) -> int:
    return _send_command(
        CommandIds.PLAYER_EQUIPMENT_REPAIR_REQ,
        {
            "item_uid": item_uid,
        }
    )

# 请求刷新当前玩家的背包摘要。
# page/category/page_size 仅对新版背包 UI 生效；旧调用不传时默认仍返回第 1 页、28 条、全部分类。
func request_bag_list(page: int = 1, page_size: int = 28, category: String = "all") -> int:
    return _send_command(
        CommandIds.BAG_LIST_REQ,
        {
            "container_type": "bag",
            "page": page,
            "page_size": page_size,
            "category": category,
        }
    )

# 请求刷新指定容器的完整快照；当前主要用于仓库等非随身容器。
func request_container_list(container_type: String) -> int:
    return _send_command(
        CommandIds.CONTAINER_LIST_REQ,
        {
            "container_type": container_type,
        }
    )

# 请求刷新当前玩家的钱包快照。
func request_wallet() -> int:
    return _send_command(CommandIds.WALLET_QUERY_REQ, {})

# 请求主动使用当前容器格子中的物品。
# target_pet_uid 在 target_type=pet_single 的道具（治疗、神符解锁等）上必填。
# target_item_uid 在 target_type=equipment_single 的道具（修理、强化相关）上必填。
func request_use_item(container_type: String, slot_index: int, quantity: int = 1, target_pet_uid: int = 0, target_item_uid: String = "") -> int:
    var payload: Dictionary = {
        "container_type": container_type,
        "slot_index": slot_index,
        "quantity": quantity,
    }
    if target_pet_uid > 0:
        payload["target_pet_uid"] = target_pet_uid
    var normalized_item_uid: String = target_item_uid.strip_edges()
    if not normalized_item_uid.is_empty():
        payload["target_item_uid"] = normalized_item_uid
    return _send_command(CommandIds.USE_ITEM_REQ, payload)

# 请求丢弃当前容器格子中的物品；实例化物品应传 item_uid，可堆叠物品可传部分 quantity。
func request_drop_item(container_type: String, slot_index: int, quantity: int = 1, item_uid: String = "") -> int:
    var payload: Dictionary = {
        "container_type": container_type,
        "slot_index": slot_index,
        "quantity": quantity,
    }
    var normalized_uid: String = item_uid.strip_edges()
    if not normalized_uid.is_empty():
        payload["item_uid"] = normalized_uid
    return _send_command(CommandIds.DROP_ITEM_REQ, payload)

# 请求把背包指定格子的部分或全部物品存入仓库。
func request_bag_to_warehouse(entity_id: int, from_slot_index: int, quantity: int) -> int:
    return _send_command(
        CommandIds.BAG_TO_WAREHOUSE_REQ,
        {
            "entity_id": entity_id,
            "from_slot_index": from_slot_index,
            "quantity": quantity,
        }
    )

# 请求把仓库指定格子的部分或全部物品取回背包。
func request_warehouse_to_bag(entity_id: int, from_slot_index: int, quantity: int) -> int:
    return _send_command(
        CommandIds.WAREHOUSE_TO_BAG_REQ,
        {
            "entity_id": entity_id,
            "from_slot_index": from_slot_index,
            "quantity": quantity,
        }
    )

# 请求刷新当前玩家的任务列表。
func request_quest_list() -> int:
    return _send_command(CommandIds.QUEST_LIST_REQ, {})

# 请求接取指定任务。
func accept_quest(quest_id: int, npc_id: int = 0) -> int:
    return _send_command(CommandIds.QUEST_ACCEPT_REQ, {"quest_id": quest_id, "npc_id": npc_id})

# 请求提交指定任务；NPC 交付任务时同时带上提交 NPC。
func submit_quest(quest_id: int, npc_id: int = 0) -> int:
    return _send_command(CommandIds.QUEST_SUBMIT_REQ, {"quest_id": quest_id, "npc_id": npc_id})

# 请求切换当前追踪任务。
func track_quest(quest_id: int) -> int:
    return _send_command(CommandIds.QUEST_TRACK_REQ, {"quest_id": quest_id})

## 向服务端提交放弃任务请求；能否放弃完全由服务端按任务模板与当前状态判定。
## quest_id 为要放弃的任务 ID，返回请求序列号供 UI 等待回包。
func abandon_quest(quest_id: int) -> int:
    return _send_command(CommandIds.QUEST_ABANDON_REQ, {"quest_id": quest_id})

## 通知服务端指定场景剧情已经播放完毕，由服务端落库剧情 flag 并执行任务/NPC 解锁。
func ack_scene_trigger(trigger_code: String) -> int:
    return _send_command(CommandIds.SCENE_TRIGGER_ACK_REQ, {"trigger_code": trigger_code})

# 向服务端提交与指定实体的交互意图。
func request_interact(entity_id: int) -> int:
    return _send_command(
        CommandIds.INTERACT_REQ,
        {
            "entity_id": entity_id,
            "self_pos": _build_battle_self_pos_payload(),
        }
    )

# 客户端本地判定暗雷触发后，向服务端上报并请求权威开战。
func request_wild_encounter(scene_id: int, move_seq: int) -> void:
    _send_command(
        CommandIds.WILD_ENCOUNTER_REQ,
        {
            "scene_id": scene_id,
            "move_seq": move_seq,
            "self_pos": _build_battle_self_pos_payload(),
        }
    )

# 向服务端提交 NPC 菜单拉取请求。
func request_npc_menu(entity_id: int) -> int:
    return _send_command(
        CommandIds.NPC_MENU_REQ,
        {
            "entity_id": entity_id,
        }
    )

## 一次请求当前场景全部 NPC 的动态菜单；响应在后台写入地图缓存，不阻塞玩家进入地图。
func request_npc_menu_batch(scene_id: int) -> int:
    return _send_command(
        CommandIds.NPC_MENU_BATCH_REQ,
        {
            "scene_id": scene_id,
        }
    )

# 向服务端提交 NPC 菜单项执行请求。
func request_npc_action(entity_id: int, entry_id: String) -> int:
    return _send_command(
        CommandIds.NPC_ACTION_REQ,
        {
            "entity_id": entity_id,
            "entry_id": entry_id,
            "self_pos": _build_battle_self_pos_payload(),
        }
    )

# 向服务端提交“继续当前 NPC 剧情”的请求。
func request_npc_dialogue_next(entity_id: int, dialogue_id: int, node_id: String) -> int:
    return _send_command(
        CommandIds.NPC_DIALOGUE_NEXT_REQ,
        {
            "entity_id": entity_id,
            "dialogue_id": dialogue_id,
            "node_id": node_id,
        }
    )

# 向服务端提交“选择当前 NPC 剧情分支”的请求。
func request_npc_dialogue_choose(entity_id: int, dialogue_id: int, node_id: String, option_id: String) -> int:
    return _send_command(
        CommandIds.NPC_DIALOGUE_CHOOSE_REQ,
        {
            "entity_id": entity_id,
            "dialogue_id": dialogue_id,
            "node_id": node_id,
            "option_id": option_id,
        }
    )

# 向服务端提交商店购买请求；shop_id 当前等同于商店 NPC 的 entity_id。
func request_buy_item(shop_id: int, item_id: int, quantity: int = 1) -> int:
    return _send_command(
        CommandIds.BUY_ITEM_REQ,
        {
            "shop_id": shop_id,
            "goods_id": item_id,
            "item_id": item_id,
            "quantity": quantity,
        }
    )

## 向服务端提交背包物品出售请求；shop_id 为附近商店 NPC 的 entity_id。
## slot_index 与 item_id 共同标识要卖的格子，服务端会校验两者一致，防止旧快照误卖其它物品。
## 返回请求序列号，供带 loading 的 UI 等待回包。
func request_sell_item(shop_id: int, slot_index: int, item_id: int, quantity: int = 1) -> int:
    return _send_command(
        CommandIds.SELL_ITEM_REQ,
        {
            "shop_id": shop_id,
            "slot_index": slot_index,
            "item_id": item_id,
            "quantity": quantity,
        }
    )

# 向服务端发起一次单人 PVP 挑战请求。
func request_pvp_challenge(target_player_id: int) -> void:
    _send_command(
        CommandIds.PVP_CHALLENGE_REQ,
        {
            "op_id": _take_battle_op_id(),
            "target_player_id": target_player_id,
        }
    )

# 对收到的单人 PVP 邀请提交接受或拒绝结果。
func reply_pvp_challenge(challenge_id: int, accept: bool) -> void:
    _send_command(
        CommandIds.PVP_CHALLENGE_REPLY_REQ,
        {
            "challenge_id": challenge_id,
            "accept": accept,
        }
    )

# 向服务端提交一条战斗动作意图。
func submit_battle_action(
    battle_id: int,
    battle_round: int,
    actor_id: int,
    target_id: int,
    action_type: int = 1,
    skill_id: int = DEFAULT_BATTLE_SKILL_ID
) -> void:
    _send_command(
        CommandIds.BATTLE_ACTION_REQ,
        {
            "op_id": _take_battle_op_id(),
            "battle_id": battle_id,
            "round": battle_round,
            "action_type": action_type,
            "actor_id": actor_id,
            "skill_id": skill_id,
            "target_id": target_id,
        }
    )

# 向服务端切换当前战斗是否进入自动托管。
func set_battle_auto(battle_id: int, battle_round: int, enabled: bool) -> void:
    _send_command(
        CommandIds.BATTLE_ACTION_REQ,
        {
            "op_id": _take_battle_op_id(),
            "battle_id": battle_id,
            "round": battle_round,
            "action_type": 5,
            "actor_id": 0,
            "skill_id": 0,
            "target_id": 0,
            "auto_battle_enabled": enabled,
        }
    )

# 统一接收开发态消息并交给消息路由器分发。
func _on_dev_message_received(cmd: int, seq: int, _code: int, payload: Dictionary) -> void:
    ## 仅处理当前鉴权的回执。失败交由登录流程重试，避免提前弹出全局错误。
    if cmd == CommandIds.WS_AUTH_RESP and _pending_request_cmds_by_seq.get(seq, 0) != CommandIds.WS_AUTH_REQ:
        return
    if _ws_login_running and _login_auth_seq > 0 and seq == _login_auth_seq:
        if not _login_ws_error.is_empty():
            return
        if cmd == CommandIds.ERROR_PUSH or (cmd == CommandIds.WS_AUTH_RESP and _code != 0):
            _login_ws_error = ServerErrorMessages.format(int(payload.get("code", _code)), str(payload.get("msg", "实时鉴权失败")))
            return
        if cmd == CommandIds.WS_AUTH_RESP and str(payload.get("session_id", "")).is_empty():
            _login_ws_error = "实时鉴权响应缺少会话信息"
            return
    var dispatch_started_us: int = Time.get_ticks_usec()
    if CommandIds.should_log_result(cmd):
        _emit_server_result_log(cmd, _format_ws_result_log(cmd, payload))
        _log_battle_payload_debug(cmd, payload)
        _log_bag_payload_debug(cmd, payload)
    # 先路由业务处理器写入 GameState，再结束 request_finished，避免 UI 读到旧快照。
    # 登录页发起的 ENTER_WORLD_RESP 只需要唤醒 request_finished，主场景尚未注册世界处理器时不应刷 warning。
    if MessageRouter.has_handler(cmd) or _request_cmd_for_response(cmd) == 0:
        MessageRouter.route_message(cmd, payload)
    _finish_request_timing(cmd, seq, _code, dispatch_started_us)
    _resolve_request_completion(cmd, seq, _code, payload)

# 底层 WebSocket 建连成功后自动发起业务鉴权。
func _on_websocket_opened() -> void:
    _request_timing_pending.clear()
    _request_timing_upload.clear()
    authenticate_ws()

# 底层 WebSocket 关闭后同步清空鉴权状态。
func _on_websocket_closed(_code: int, _reason: String) -> void:
    _request_timing_pending.clear()
    _request_timing_upload.clear()
    NetClient.set_authenticated(false)
    if _ws_login_running:
        if _login_ws_error.is_empty():
            _login_ws_error = "实时连接已断开"
        return
    if _should_try_reconnect():
        _set_reconnect_in_progress(true)
        GameState.set_ws_authenticated(false, true)
        call_deferred("_reconnect_ws")
        return
    GameState.set_ws_authenticated(false)

# 处理 WebSocket 鉴权成功回执，并配置心跳和会话状态。
func _on_ws_auth_response(payload: Dictionary) -> void:
    _ws_login_running = false
    _login_auth_seq = 0
    _set_reconnect_in_progress(false)
    GameState.store_ws_session(payload)
    NetClient.set_authenticated(true)
    NetClient.configure_heartbeat(GameState.heartbeat_sec)
    session_authenticated.emit(payload)

# 处理断线重连成功回执，并把世界/战斗快照重新分发给现有控制器。
func _on_reconnect_response(payload: Dictionary) -> void:
    _set_reconnect_in_progress(false)
    GameState.store_ws_session(payload)
    NetClient.set_authenticated(true)
    NetClient.configure_heartbeat(GameState.heartbeat_sec)
    session_authenticated.emit(payload)

    var world_variant: Variant = payload.get("world", {})
    if world_variant is Dictionary:
        MessageRouter.route_message(CommandIds.WORLD_RESYNC_PUSH, world_variant)

    var battle_start_variant: Variant = payload.get("battle_start", {})
    if battle_start_variant is Dictionary and not battle_start_variant.is_empty():
        MessageRouter.route_message(CommandIds.BATTLE_START_PUSH, battle_start_variant)
        var replay_states_variant: Variant = payload.get("battle_replay_states", [])
        var replay_states: Array = replay_states_variant if replay_states_variant is Array else []
        if not replay_states.is_empty():
            for replay_state_variant in replay_states:
                if replay_state_variant is Dictionary:
                    MessageRouter.route_message(CommandIds.BATTLE_STATE_PUSH, replay_state_variant)
        else:
            var battle_state_variant: Variant = payload.get("battle_state", {})
            if battle_state_variant is Dictionary and not battle_state_variant.is_empty():
                MessageRouter.route_message(CommandIds.BATTLE_STATE_PUSH, battle_state_variant)
    else:
        var battle_result_variant: Variant = payload.get("battle_result", {})
        if battle_result_variant is Dictionary and not battle_result_variant.is_empty():
            MessageRouter.route_message(CommandIds.BATTLE_RESULT_PUSH, battle_result_variant)
        else:
            GameState.clear_battle_state()

    # 重连恢复后的任务、宠物和背包摘要统一重新拉一次，避免战斗托管期间的
    # 成长与任务进度只停留在本地旧缓存。
    request_pet_list()
    request_bag_list()
    request_wallet()
    request_quest_list()

# 处理心跳回包，当前仅用于维持链路，无额外业务逻辑。
func _on_heartbeat_response(_payload: Dictionary) -> void:
    pass

# 处理服务端强制下线推送。
func _on_force_offline_push(payload: Dictionary) -> void:
    _set_reconnect_in_progress(false)
    GameState.set_ws_authenticated(false)
    # 提取服务端返回的下线原因文本。
    var reason := str(payload.get("reason", "account logged in elsewhere"))
    kicked.emit(reason)

# 处理服务端错误推送，并转为统一提示事件。
func _on_error_push(payload: Dictionary) -> void:
    var error_code: int = int(payload.get("code", 0))
    var message := str(payload.get("msg", "server returned an error push"))
    var display_message: String = ServerErrorMessages.format(error_code, message)
    _emit_server_result_log(
        CommandIds.ERROR_PUSH,
        "ERROR code=%d msg=%s" % [error_code, message]
    )
    if _reconnect_in_progress:
        _set_reconnect_in_progress(false)
        GameState.set_ws_authenticated(false)
        kicked.emit(display_message)
        return
    show_error(display_message, error_code)

# 处理服务端普通公告推送，并兼容不同字段名。
func _on_notice_push(payload: Dictionary) -> void:
    notice_received.emit(str(payload.get("message", payload.get("msg", ""))))

# 处理服务端踢下线推送。
func _on_kickout_push(payload: Dictionary) -> void:
    _set_reconnect_in_progress(false)
    GameState.set_ws_authenticated(false)
    # 提取服务端返回的踢下线原因文本。
    var reason := str(payload.get("reason", payload.get("msg", "kicked by server")))
    kicked.emit(reason)

func is_reconnecting() -> bool:
    return _reconnect_in_progress


## 客户端正式运行不再输出协议日志；保留统一入口可避免改动网络请求与回包处理链路。
func _emit_server_result_log(_cmd: int, _message: String) -> void:
    pass


# 包装全部由 App 发起的 WebSocket 请求，统一补充发送日志，便于核对
# 客户端按钮是否真的触发了服务端权威链路。
func _send_command(cmd: int, payload: Dictionary) -> int:
    var sent_us: int = Time.get_ticks_usec()
    var seq: int = NetClient.send_command(cmd, payload)
    if seq > 0:
        _begin_request_timing(cmd, seq, sent_us)
        _pending_request_cmds_by_seq[seq] = cmd
        var seqs_variant: Variant = _pending_request_seqs_by_cmd.get(cmd, [])
        var seqs: Array = seqs_variant if seqs_variant is Array else []
        seqs.append(seq)
        _pending_request_seqs_by_cmd[cmd] = seqs
    return seq


# 根据收到的回包消息，结束对应请求的等待状态。这样 UI 可以在数据真正准备好之后再显示。
func _resolve_request_completion(cmd: int, seq: int, code: int, payload: Dictionary) -> void:
    if cmd == CommandIds.ERROR_PUSH:
        var failed_request_cmd := int(_pending_request_cmds_by_seq.get(seq, 0))
        if failed_request_cmd != 0:
            _consume_pending_request(failed_request_cmd, seq)
            request_finished.emit(failed_request_cmd, seq, false, cmd, payload)
        return

    var request_cmd := _request_cmd_for_response(cmd)
    if cmd == CommandIds.NPC_DIALOGUE_RESP:
        if _pending_request_seqs_by_cmd.has(CommandIds.NPC_DIALOGUE_NEXT_REQ):
            request_cmd = CommandIds.NPC_DIALOGUE_NEXT_REQ
        elif _pending_request_seqs_by_cmd.has(CommandIds.NPC_DIALOGUE_CHOOSE_REQ):
            request_cmd = CommandIds.NPC_DIALOGUE_CHOOSE_REQ
    if request_cmd == 0:
        return

    var matched_seq := _pop_pending_seq_for_cmd(request_cmd)
    if matched_seq == 0:
        return
    _pending_request_cmds_by_seq.erase(matched_seq)
    var succeeded: bool = code == 0
    request_finished.emit(request_cmd, matched_seq, succeeded, cmd, payload)


# 把响应消息号映射回最初发出的请求消息号，供等待中的 UI 找到自己的回包。
func _request_cmd_for_response(response_cmd: int) -> int:
    match response_cmd:
        CommandIds.WS_AUTH_RESP:
            return CommandIds.WS_AUTH_REQ
        CommandIds.RECONNECT_RESP:
            return CommandIds.RECONNECT_REQ
        CommandIds.ENTER_WORLD_RESP:
            return CommandIds.ENTER_WORLD_REQ
        CommandIds.MOVE_INTENT_RESP:
            return CommandIds.MOVE_INTENT_REQ
        CommandIds.INTERACT_RESP:
            return CommandIds.INTERACT_REQ
        CommandIds.WILD_ENCOUNTER_RESP:
            return CommandIds.WILD_ENCOUNTER_REQ
        CommandIds.NPC_ACTION_RESP:
            return CommandIds.NPC_ACTION_REQ
        CommandIds.NPC_MENU_RESP:
            return CommandIds.NPC_MENU_REQ
        CommandIds.NPC_MENU_BATCH_RESP:
            return CommandIds.NPC_MENU_BATCH_REQ
        CommandIds.PET_LIST_RESP:
            return CommandIds.PET_LIST_REQ
        CommandIds.PET_LINEUP_SET_RESP:
            return CommandIds.PET_LINEUP_SET_REQ
        CommandIds.PLAYER_ALLOCATE_ATTR_RESP:
            return CommandIds.PLAYER_ALLOCATE_ATTR_REQ
        CommandIds.PLAYER_PROFILE_RESP:
            return CommandIds.PLAYER_PROFILE_REQ
        CommandIds.PET_ALLOCATE_ATTR_RESP:
            return CommandIds.PET_ALLOCATE_ATTR_REQ
        CommandIds.PLAYER_EQUIPMENT_LIST_RESP:
            return CommandIds.PLAYER_EQUIPMENT_LIST_REQ
        CommandIds.PLAYER_EQUIP_RESP:
            return CommandIds.PLAYER_EQUIP_REQ
        CommandIds.PLAYER_UNEQUIP_RESP:
            return CommandIds.PLAYER_UNEQUIP_REQ
        CommandIds.PLAYER_EQUIPMENT_ENHANCE_RESP:
            return CommandIds.PLAYER_EQUIPMENT_ENHANCE_REQ
        CommandIds.PLAYER_EQUIPMENT_REPAIR_RESP:
            return CommandIds.PLAYER_EQUIPMENT_REPAIR_REQ
        CommandIds.PET_ARTIFACT_EQUIP_RESP:
            return CommandIds.PET_ARTIFACT_EQUIP_REQ
        CommandIds.PET_ARTIFACT_UNEQUIP_RESP:
            return CommandIds.PET_ARTIFACT_UNEQUIP_REQ
        CommandIds.PET_SKILL_DETAIL_RESP:
            return CommandIds.PET_SKILL_DETAIL_REQ
        CommandIds.USE_ITEM_RESP:
            return CommandIds.USE_ITEM_REQ
        CommandIds.DROP_ITEM_RESP:
            return CommandIds.DROP_ITEM_REQ
        CommandIds.BATTLE_ACTION_RESP:
            return CommandIds.BATTLE_ACTION_REQ
        CommandIds.PVP_CHALLENGE_RESP:
            return CommandIds.PVP_CHALLENGE_REQ
        CommandIds.PVP_CHALLENGE_REPLY_RESP:
            return CommandIds.PVP_CHALLENGE_REPLY_REQ
        CommandIds.BAG_LIST_RESP:
            return CommandIds.BAG_LIST_REQ
        CommandIds.CONTAINER_LIST_RESP:
            return CommandIds.CONTAINER_LIST_REQ
        CommandIds.BAG_TO_WAREHOUSE_RESP:
            return CommandIds.BAG_TO_WAREHOUSE_REQ
        CommandIds.WAREHOUSE_TO_BAG_RESP:
            return CommandIds.WAREHOUSE_TO_BAG_REQ
        CommandIds.WALLET_QUERY_RESP:
            return CommandIds.WALLET_QUERY_REQ
        CommandIds.BUY_ITEM_RESP:
            return CommandIds.BUY_ITEM_REQ
        CommandIds.SELL_ITEM_RESP:
            return CommandIds.SELL_ITEM_REQ
        CommandIds.QUEST_LIST_RESP:
            return CommandIds.QUEST_LIST_REQ
        CommandIds.QUEST_ACCEPT_RESP:
            return CommandIds.QUEST_ACCEPT_REQ
        CommandIds.QUEST_SUBMIT_RESP:
            return CommandIds.QUEST_SUBMIT_REQ
        CommandIds.QUEST_TRACK_RESP:
            return CommandIds.QUEST_TRACK_REQ
        CommandIds.QUEST_ABANDON_RESP:
            return CommandIds.QUEST_ABANDON_REQ
        CommandIds.SCENE_TRIGGER_ACK_RESP:
            return CommandIds.SCENE_TRIGGER_ACK_REQ
        _:
            return 0


# 从命令对应的等待队列中弹出最早发出的请求序列号，保证连续点击时仍按顺序完成。
func _pop_pending_seq_for_cmd(request_cmd: int) -> int:
    var seqs_variant: Variant = _pending_request_seqs_by_cmd.get(request_cmd, [])
    if seqs_variant is not Array or seqs_variant.is_empty():
        return 0
    var seqs: Array = seqs_variant
    var matched_seq := int(seqs[0])
    seqs.remove_at(0)
    if seqs.is_empty():
        _pending_request_seqs_by_cmd.erase(request_cmd)
    else:
        _pending_request_seqs_by_cmd[request_cmd] = seqs
    return matched_seq


# 发生错误推送时，需要按原始序列号把等待队列中的条目一并移除，避免后续请求错配。
func _consume_pending_request(request_cmd: int, seq: int) -> void:
    _pending_request_cmds_by_seq.erase(seq)
    var seqs_variant: Variant = _pending_request_seqs_by_cmd.get(request_cmd, [])
    if seqs_variant is not Array:
        return
    var seqs: Array = seqs_variant
    var target_index := seqs.find(seq)
    if target_index == -1:
        return
    seqs.remove_at(target_index)
    if seqs.is_empty():
        _pending_request_seqs_by_cmd.erase(request_cmd)
    else:
        _pending_request_seqs_by_cmd[request_cmd] = seqs


# 组装 HTTP 请求结果日志，优先展示状态码、业务码和消息文本。
func _format_http_result_log(path: String, response: Dictionary) -> String:
    var code := int(response.get("code", 0))
    var http_status := int(response.get("http_status", 0))
    var message := str(response.get("msg", ""))
    var data_variant: Variant = response.get("data", {})
    var data: Dictionary = data_variant if data_variant is Dictionary else {}
    var summary := "HTTP %s -> http=%d code=%d" % [path, http_status, code]
    if not message.is_empty():
        summary += " msg=%s" % message
    var player_id := int(data.get("player_id", 0))
    if player_id > 0:
        summary += " player_id=%d" % player_id
    return summary


# 把战斗相关载荷序列化成 JSON，便于在调试构建下核对字段。
func _format_battle_payload_json(payload: Dictionary) -> String:
    return JSON.stringify(payload, "\t")


# 调试构建下把战斗载荷完整 JSON 输出到控制台；不进入 HUD，避免 RichTextLabel 内存膨胀。
func _log_battle_payload_debug(_cmd: int, _payload: Dictionary) -> void:
    pass


# 调试构建下把背包/装备/丢弃载荷完整 JSON 输出到控制台。
func _log_bag_payload_debug(_cmd: int, _payload: Dictionary) -> void:
    pass


# 组装 WebSocket 请求结果日志；只保留摘要字段，完整 JSON 见 _log_battle_payload_debug。
func _format_ws_result_log(cmd: int, payload: Dictionary) -> String:
    var summary := "%s" % CommandIds.name_of(cmd)

    if payload.has("accepted"):
        summary += " accepted=%s" % str(bool(payload.get("accepted", false)))
    if payload.has("reason"):
        summary += " reason=%s" % str(payload.get("reason", ""))
    if payload.has("msg"):
        summary += " msg=%s" % str(payload.get("msg", ""))
    if payload.has("battle_id"):
        summary += " battle_id=%s" % str(payload.get("battle_id", 0))
    if payload.has("scene_id"):
        summary += " scene_id=%s" % str(payload.get("scene_id", 0))
    if payload.has("challenge_id"):
        summary += " challenge_id=%s" % str(payload.get("challenge_id", 0))

    # 这些摘要字段能帮助快速判断世界、宠物和战斗结果是否正确返回，
    # 但又不会像整包 JSON 那样在移动端 HUD 里刷出过长文本。
    if payload.has("lineup"):
        var lineup_variant: Variant = payload.get("lineup", [])
        if lineup_variant is Array:
            summary += " lineup=%d" % lineup_variant.size()
    if payload.has("pets"):
        var pets_variant: Variant = payload.get("pets", [])
        if pets_variant is Array:
            summary += " pets=%d" % pets_variant.size()
    if payload.has("allies"):
        var allies_variant: Variant = payload.get("allies", [])
        if allies_variant is Array:
            summary += " allies=%d" % allies_variant.size()
    if payload.has("enemies"):
        var enemies_variant: Variant = payload.get("enemies", [])
        if enemies_variant is Array:
            summary += " enemies=%d" % enemies_variant.size()
    if payload.has("events"):
        var events_variant: Variant = payload.get("events", [])
        if events_variant is Array:
            summary += " events=%d" % events_variant.size()
    if payload.has("frame"):
        summary += " frame=%s" % str(payload.get("frame", 0))
    if payload.has("round"):
        summary += " round=%s" % str(payload.get("round", 0))
    if payload.has("phase"):
        summary += " phase=%s" % str(payload.get("phase", ""))
    if payload.has("code"):
        summary += " code=%s" % str(payload.get("code", 0))
    if payload.has("item_id"):
        summary += " item_id=%s" % str(payload.get("item_id", 0))
    if payload.has("item_name"):
        summary += " item_name=%s" % str(payload.get("item_name", ""))
    if payload.has("item_uid"):
        summary += " item_uid=%s" % str(payload.get("item_uid", ""))
    if payload.has("slot_index"):
        summary += " slot_index=%s" % str(payload.get("slot_index", 0))
    if payload.has("quantity"):
        summary += " quantity=%s" % str(payload.get("quantity", 0))
    if payload.has("dropped_quantity"):
        summary += " dropped_quantity=%s" % str(payload.get("dropped_quantity", 0))
    if payload.has("used_quantity"):
        summary += " used_quantity=%s" % str(payload.get("used_quantity", 0))
    if payload.has("container_type"):
        summary += " container_type=%s" % str(payload.get("container_type", ""))
    if payload.has("items"):
        var items_variant: Variant = payload.get("items", [])
        if items_variant is Array:
            summary += " items=%d" % items_variant.size()
    if payload.has("success"):
        summary += " success=%s" % str(bool(payload.get("success", false)))
    return summary


# 组装客户端发出的请求日志；只保留关键标识，完整 JSON 见 _log_battle_payload_debug。
func _format_ws_request_log(cmd: int, payload: Dictionary) -> String:
    var summary := "REQ %s" % CommandIds.name_of(cmd)
    if payload.has("entity_id"):
        summary += " entity_id=%s" % str(payload.get("entity_id", 0))
    if payload.has("target_player_id"):
        summary += " target_player_id=%s" % str(payload.get("target_player_id", 0))
    if payload.has("challenge_id"):
        summary += " challenge_id=%s" % str(payload.get("challenge_id", 0))
    if payload.has("quest_id"):
        summary += " quest_id=%s" % str(payload.get("quest_id", 0))
    if payload.has("battle_id"):
        summary += " battle_id=%s" % str(payload.get("battle_id", 0))
    if payload.has("container_type"):
        summary += " container_type=%s" % str(payload.get("container_type", ""))
    if payload.has("slot_index"):
        summary += " slot_index=%s" % str(payload.get("slot_index", 0))
    if payload.has("bag_slot_index"):
        summary += " bag_slot_index=%s" % str(payload.get("bag_slot_index", 0))
    if payload.has("item_uid"):
        summary += " item_uid=%s" % str(payload.get("item_uid", ""))
    if payload.has("item_id"):
        summary += " item_id=%s" % str(payload.get("item_id", 0))
    if payload.has("quantity"):
        summary += " quantity=%s" % str(payload.get("quantity", 0))
    if payload.has("equip_slot"):
        summary += " equip_slot=%s" % str(payload.get("equip_slot", ""))
    if payload.has("cost_item_id"):
        summary += " cost_item_id=%s" % str(payload.get("cost_item_id", 0))
    if payload.has("pet_uids"):
        var pet_uids_variant: Variant = payload.get("pet_uids", [])
        if pet_uids_variant is Array:
            summary += " pet_uids=%d" % pet_uids_variant.size()
    return summary

func _should_try_reconnect() -> bool:
    return GameState.player_id > 0 and not GameState.reconnect_token.is_empty()

func _reconnect_ws() -> void:
    if not _reconnect_in_progress:
        return
    var err := NetClient.connect_to_server()
    if err != OK:
        _set_reconnect_in_progress(false)
        GameState.set_ws_authenticated(false)
        show_error("断线重连失败，请重新登录。")

func _set_reconnect_in_progress(in_progress: bool) -> void:
    if _reconnect_in_progress == in_progress:
        return
    _reconnect_in_progress = in_progress
    reconnect_state_changed.emit(_reconnect_in_progress)

## 构造开战请求附带的客户端场景坐标，与服务端 return_pos 使用同一坐标系。
func _build_battle_self_pos_payload() -> Dictionary:
    var scene_x: int = int(round(float(GameState.player_snapshot.get("x", 0.0))))
    var scene_y: int = int(round(float(GameState.player_snapshot.get("y", 0.0))))
    return {
        "x": scene_x,
        "y": scene_y,
    }

# 返回下一个战斗类请求使用的操作标识，并在上限后回绕。
func _take_battle_op_id() -> int:
    # 暂存当前可返回的操作标识。
    var op_id := _next_battle_op_id
    _next_battle_op_id += 1
    if _next_battle_op_id > 0x7FFFFFFF:
        _next_battle_op_id = 1
    return op_id


## 仅观测主要数据面板与 NPC 菜单，不对高频移动或心跳逐包记录。
## cmd 是请求命令；返回该命令是否需要进入有界诊断采样。
func _is_timed_request(cmd: int) -> bool:
    return cmd in [CommandIds.BAG_LIST_REQ, CommandIds.PET_LIST_REQ, CommandIds.PET_SKILL_DETAIL_REQ, CommandIds.PLAYER_PROFILE_REQ, CommandIds.PLAYER_EQUIPMENT_LIST_REQ, CommandIds.NPC_MENU_REQ, CommandIds.ENTER_WORLD_REQ]


## 保存指定 cmd、seq 的单调发送时刻 sent_us；丢弃过期诊断，不操作业务等待表。
func _begin_request_timing(cmd: int, seq: int, sent_us: int) -> void:
    if not _is_timed_request(cmd):
        return
    _prune_request_timing_pending(sent_us)
    while _request_timing_pending.size() >= REQUEST_TIMING_PENDING_LIMIT:
        _request_timing_pending.erase(_request_timing_pending.keys()[0])
    _request_timing_pending[seq] = {"cmd": cmd, "sent_us": sent_us}


## response_cmd、seq、code 来自回包；dispatch_started_us 是进入路由前的单调时刻。
## 响应等待包含收发排队、服务端和网络，不等同于纯网络 RTT；分发不包含后续绘制。
func _finish_request_timing(response_cmd: int, seq: int, code: int, dispatch_started_us: int) -> void:
    if seq <= 0 or not _request_timing_pending.has(seq):
        return
    var entry: Dictionary = _request_timing_pending[seq]
    var request_cmd: int = int(entry.get("cmd", 0))
    if response_cmd != CommandIds.ERROR_PUSH and _request_cmd_for_response(response_cmd) != request_cmd:
        return
    _request_timing_pending.erase(seq)
    var completed_us: int = Time.get_ticks_usec()
    var sent_us: int = int(entry.get("sent_us", completed_us))
    var total_us: int = maxi(completed_us - sent_us, 0)
    if total_us > REQUEST_TIMING_EXPIRY_US:
        _queue_request_timing_timeout(request_cmd)
        return
    var sample: Dictionary = {
        "seq": seq,
        "response_cmd": response_cmd,
        "succeeded": code == 0,
        "response_us": maxi(dispatch_started_us - sent_us, 0),
        "dispatch_us": maxi(completed_us - dispatch_started_us, 0),
        "total_us": total_us,
    }
    var samples: Array = _request_timing_samples.get(request_cmd, [])
    samples.append(sample)
    if samples.size() > REQUEST_TIMING_SAMPLE_LIMIT:
        samples.pop_front()
    _request_timing_samples[request_cmd] = samples
    _request_timing_upload.append({
        "cmd": request_cmd,
        "total_us": total_us,
        "response_us": int(sample["response_us"]),
        "dispatch_us": int(sample["dispatch_us"]),
        "succeeded": bool(sample["succeeded"]),
    })
    if _request_timing_upload.size() > 32:
        _request_timing_upload.pop_front()

    if total_us >= 500000:
        print("[request-timing] cmd=%d seq=%d response_us=%d dispatch_us=%d total_us=%d succeeded=%s" % [request_cmd, seq, sample["response_us"], sample["dispatch_us"], total_us, str(sample["succeeded"])])


## 返回 cmd 最近样本的 P50/P95 与最后一条诊断副本，未采样时返回空字典。
## 所有 *_us 均为整数微秒；统计只按需计算，不在每个回包中排序。
func get_request_timing_stats(cmd: int) -> Dictionary:
    var samples: Array = _request_timing_samples.get(cmd, [])
    if samples.is_empty():
        return {}
    var totals: Array[int] = []
    for sample: Dictionary in samples:
        totals.append(int(sample.get("total_us", 0)))
    totals.sort()
    return {
        "sample_count": totals.size(),
        "p50_us": totals[ceili(float(totals.size()) * 0.5) - 1],
        "p95_us": totals[ceili(float(totals.size()) * 0.95) - 1],
        "last": (samples.back() as Dictionary).duplicate(true),
    }


## 取走待上报诊断样本的副本，返回最多 32 条原始整数耗时；断线或丢包不会重试业务请求。
func take_request_timing_upload() -> Array[Dictionary]:
    _prune_request_timing_pending(Time.get_ticks_usec())
    ## 上报与本地窗口分开，避免重复把历史统计送入服务端分位窗口。
    var result: Array[Dictionary] = _request_timing_upload.duplicate(true)
    _request_timing_upload.clear()
    return result


## now_us 是本机单调时钟；超过诊断期限只计数，不改变 loading、业务等待或重试规则。
func _prune_request_timing_pending(now_us: int) -> void:
    for pending_seq: Variant in _request_timing_pending.keys():
        ## 每个过期请求只移出诊断表一次，下一次心跳不重复累计。
        var entry: Dictionary = _request_timing_pending[pending_seq]
        if now_us - int(entry.get("sent_us", 0)) > REQUEST_TIMING_EXPIRY_US:
            _request_timing_pending.erase(pending_seq)
            _queue_request_timing_timeout(int(entry.get("cmd", 0)))

## cmd 是被诊断的命令号；超时单列事件，不把截断值混进已完成请求的耗时分位。
func _queue_request_timing_timeout(cmd: int) -> void:
    _request_timing_upload.append({"cmd": cmd, "total_us": REQUEST_TIMING_EXPIRY_US, "response_us": REQUEST_TIMING_EXPIRY_US, "dispatch_us": 0, "succeeded": false, "timed_out": true})
    if _request_timing_upload.size() > 32:
        _request_timing_upload.pop_front()
