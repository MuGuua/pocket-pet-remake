extends Node

## 统一读取客户端当前启用的网络配置，避免本地 / 服务器地址分散在多个脚本里。
const NetworkConfigScript = preload("res://autoload/network_config.gd")

# 当前实际使用的 HTTP 基础地址。
var _base_url: String = ""
# 负责发起 HTTP 请求的节点实例。
var _request: HTTPRequest

# 初始化 HTTPRequest 节点并挂到单例下。
func _ready() -> void:
    reload_base_url_from_config()
    _request = HTTPRequest.new()
    add_child(_request)

## 重新从统一网络配置中读取当前 HTTP 基础地址。
func reload_base_url_from_config() -> void:
    _base_url = NetworkConfigScript.resolve_http_base_url()

## 返回当前生效的 HTTP 基础地址，供登录页开发工具展示。
func get_base_url() -> String:
    return _base_url

## 首次请求计入三次上限。等待期间由登录页继续保持忙碌态。
const LOGIN_MAX_ATTEMPTS: int = 3
## 从每次失败返回时开始计时，最后一次失败直接交给调用方。
const LOGIN_RETRY_SECONDS: float = 1.0
## 限制单次登录等待时间，避免连接建立后无响应导致一直无法重试。
const LOGIN_TIMEOUT_SECONDS: float = 10.0

## 使用同一组账号密码串行登录，只将成功结果或最后一次错误交给会话层。
func login(account: String, password: String, max_attempts: int = LOGIN_MAX_ATTEMPTS) -> Dictionary:
    ## 每次请求都使用最初提交的凭据。
    var payload: Dictionary = {"account": account, "password": password}
    ## 保存最后一次响应，保留服务端具体错误信息。
    var response: Dictionary = {}
    ## 鉴权重试时只换取一次新令牌，避免外层和内层重复计次。
    for attempt: int in range(clampi(max_attempts, 1, LOGIN_MAX_ATTEMPTS)):
        if attempt > 0:
            await get_tree().create_timer(LOGIN_RETRY_SECONDS, true, false, true).timeout
        response = await _request_json("/api/v1/auth/login", HTTPClient.METHOD_POST, payload, LOGIN_TIMEOUT_SECONDS)
        if int(response.get("code", 0)) != 200:
            continue
        ## HTTP 200 也可能是空包或代理错误页，必须拿到实时鉴权令牌才能继续。
        var data: Variant = response.get("data")
        if int(response.get("http_status", 0)) == 200 and data is Dictionary and data.get("ws_token") is String and not data["ws_token"].strip_edges().is_empty():
            return response
        response = {"code": ERR_PARSE_ERROR, "msg": "登录响应缺少有效的会话令牌", "data": {}}
    return response

# 发起注册接口请求，并返回统一字典结构结果。
func register_account(account: String, password: String, gender: String) -> Dictionary:
    return await _request_json(
        "/api/v1/auth/register",
        HTTPClient.METHOD_POST,
        {
            "account": account,
            "password": password,
            "gender": gender,
        }
    )

# 以 JSON 请求体发起 HTTP 请求，并把响应规范化为统一结构。
func _request_json(path: String, method: int, payload: Dictionary = {}, timeout_seconds: float = 0.0) -> Dictionary:
    if _request == null:
        return {
            "code": ERR_UNCONFIGURED,
            "msg": "http client is not ready",
            "data": {},
        }

    ## 登录与注册共用请求节点，每次按调用方指定的超时重新设置。
    _request.timeout = timeout_seconds
    # 组装当前请求使用的 HTTP 头。
    var headers: PackedStringArray = PackedStringArray(["Content-Type: application/json"])
    # 把请求载荷序列化为 JSON 文本。
    var body: String = JSON.stringify(payload)
    # 发起当前 HTTP 请求。
    var err: int = _request.request(_base_url + path, headers, method, body)
    if err != OK:
        return {
            "code": err,
            "msg": error_string(err),
            "data": {},
        }

    # 等待 HTTPRequest 返回完整响应元组。
    var result: Array = await _request.request_completed
    if result.size() < 4:
        return {
            "code": ERR_PARSE_ERROR,
            "msg": "invalid http response tuple",
            "data": {},
        }

    # 读取当前 HTTPRequest 的底层执行结果。
    var request_result: int = int(result[0])
    # 读取响应中的 HTTP 状态码。
    var http_status: int = int(result[1])
    # 读取响应中的原始字节内容。
    var body_bytes: PackedByteArray = result[3]
    # 把响应字节转换为 UTF-8 文本。
    var body_text: String = body_bytes.get_string_from_utf8()

    if request_result != HTTPRequest.RESULT_SUCCESS:
        return {
            "code": request_result,
            "msg": body_text if not body_text.strip_edges().is_empty() else "http request failed with result %d" % request_result,
            "data": {},
            "http_status": http_status,
        }

    if body_text.strip_edges().is_empty():
        return {
            "code": http_status if http_status != 0 else ERR_PARSE_ERROR,
            "msg": "empty http response body",
            "data": {},
            "http_status": http_status,
        }

    # 使用显式 JSON 解析器避免非 JSON 响应直接刷出引擎错误。
    var json: JSON = JSON.new()
    # 解析当前响应文本。
    var parse_error: Error = json.parse(body_text)
    if parse_error == OK and json.data is Dictionary:
        # 规范化服务端返回的响应字典。
        var response: Dictionary = json.data
        if not response.has("data"):
            response["data"] = {}
        response["http_status"] = http_status
        return response

    return {
        "code": http_status,
        "msg": body_text,
        "data": {},
    }
