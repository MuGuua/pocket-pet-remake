#!/usr/bin/env bash
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "$0")" && pwd)"
BACKEND_DIR="$ROOT_DIR/backend"
LOG_DIR="$ROOT_DIR/.tmp/dev-logs"
BACKEND_LOG="$LOG_DIR/backend.log"
BACKEND_BIN="$LOG_DIR/game-server"
PID_FILE="$LOG_DIR/backend.pid"
BACKEND_PORT=8080
# 预留数据库连接、缓存预热及进程退出时间，超时保留 PID 供安全重查。
BACKEND_WAIT_SECONDS=210
mkdir -p "$LOG_DIR"

# 后台子进程脱离调用方的进程组，避免终端或自动化命令结束时连带退出。
# 使用 exec 保留 $! 对应的 PID。macOS 默认没有 setsid 命令，使用系统 Perl 的 POSIX 接口。
run_detached() {
  if command -v setsid >/dev/null 2>&1; then
    exec nohup setsid "$@"
  elif [[ -x /usr/bin/perl ]]; then
    exec nohup /usr/bin/perl -MPOSIX -e 'defined POSIX::setsid() or die "setsid failed"; exec @ARGV or die "exec failed"' "$@"
  else
    exec nohup "$@"
  fi
}

# Manage only the backend launched by this script, never processes selected by port.
is_managed() {
  local pid="$1" started="$2"
  [[ "$pid" =~ ^[1-9][0-9]*$ && -n "$started" ]] || return 1
  [[ "$(ps -ww -p "$pid" -o command= 2>/dev/null || true)" == "$BACKEND_BIN" ]] || return 1
  [[ "$(ps -p "$pid" -o lstart= 2>/dev/null || true)" == "$started" ]]
}

stop_backend() {
  [[ -f "$PID_FILE" ]] || { echo "[dev.sh] no managed backend"; return 0; }
  local pid started i
  pid="$(sed -n '1p' "$PID_FILE")"
  started="$(sed -n '2p' "$PID_FILE")"
  if ! is_managed "$pid" "$started"; then echo "[dev.sh] stale PID file; no process stopped"; rm -f "$PID_FILE"; return 0; fi
  echo "[dev.sh] stopping managed backend $pid"
  kill "$pid"
  for i in {1..150}; do
    is_managed "$pid" "$started" || { rm -f "$PID_FILE"; return 0; }
    sleep 0.1
  done
  echo "[dev.sh] backend did not stop; PID file retained" >&2
  return 1
}

# 先验证监听者归属，再检查应用健康接口，避免误认同端口的其他服务。
wait_backend() {
  local pid="$1" started="$2" begin="$SECONDS" next_notice=15
  while (( SECONDS - begin < BACKEND_WAIT_SECONDS )); do
    if ! is_managed "$pid" "$started"; then
      echo "[dev.sh] backend exited; see $BACKEND_LOG" >&2
      return 1
    fi
    if lsof -nP -a -p "$pid" -iTCP:"$BACKEND_PORT" -sTCP:LISTEN -t >/dev/null 2>&1 &&
       [[ "$(curl --noproxy '*' --max-time 2 -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$BACKEND_PORT/healthz")" == 200 ]]; then
      echo "[dev.sh] backend ready on $BACKEND_PORT (PID $pid)"
      return 0
    fi
    if (( SECONDS - begin >= next_notice )); then
      echo "[dev.sh] waiting for backend PID $pid ($((SECONDS - begin))s); see $BACKEND_LOG"
      next_notice=$((next_notice + 15))
    fi
    sleep 1
  done
  echo "[dev.sh] backend not ready; PID $pid retained; see $BACKEND_LOG" >&2
  return 1
}

start_backend() {
  # 重复 start 只等待已托管实例，防止慢启动时反复打断预热。
  if [[ -f "$PID_FILE" ]]; then
    local existing_pid existing_start
    existing_pid="$(sed -n '1p' "$PID_FILE")"
    existing_start="$(sed -n '2p' "$PID_FILE")"
    if is_managed "$existing_pid" "$existing_start"; then
      wait_backend "$existing_pid" "$existing_start"
      return
    fi
  fi
  if lsof -nP -iTCP:"$BACKEND_PORT" -sTCP:LISTEN -t >/dev/null 2>&1; then
    echo "[dev.sh] port $BACKEND_PORT is in use; no process stopped" >&2
    return 1
  fi
  local config_file="${PP_CONFIG_FILE:-}" local_config="$HOME/.config/pocket-pet-remake/config.yaml" pid started
  if [[ -z "$config_file" && -f "$local_config" ]]; then config_file="$local_config"; fi
  echo "[dev.sh] building backend"
  (cd "$BACKEND_DIR" && go build -o "$BACKEND_BIN" ./server/cmd/game-server)
  cd "$BACKEND_DIR"
  PP_CONFIG_FILE="$config_file" run_detached "$BACKEND_BIN" </dev/null >"$BACKEND_LOG" 2>&1 &
  pid=$!
  started="$(ps -p "$pid" -o lstart= 2>/dev/null || true)"
  if [[ -z "$started" ]]; then echo "[dev.sh] backend failed to launch; see $BACKEND_LOG" >&2; return 1; fi
  printf '%s\n%s\n' "$pid" "$started" >"$PID_FILE"
  sleep 0.2
  wait_backend "$pid" "$started"
}

ADMIN_DIR="$ROOT_DIR/admin"
ADMIN_VITE="$ADMIN_DIR/node_modules/vite/bin/vite.js"
ADMIN_LOG="$LOG_DIR/admin.log"
ADMIN_PID_FILE="$LOG_DIR/admin.pid"

# 同时核对 Node 可执行文件、项目 Vite 入口和启动时间。
is_admin_managed() {
  local pid="$1" started="$2" command
  [[ "$pid" =~ ^[1-9][0-9]*$ && -n "$started" ]] || return 1
  command="$(ps -ww -p "$pid" -o command= 2>/dev/null || true)"
  [[ "$command" == "node $ADMIN_VITE "* || "$command" == */"node $ADMIN_VITE "* ]] || return 1
  [[ "$(ps -p "$pid" -o lstart= 2>/dev/null || true)" == "$started" ]]
}

stop_admin() {
  [[ -f "$ADMIN_PID_FILE" ]] || { echo "[dev.sh] no managed admin"; return 0; }
  local pid started i
  pid="$(sed -n '1p' "$ADMIN_PID_FILE")"
  started="$(sed -n '2p' "$ADMIN_PID_FILE")"
  if ! is_admin_managed "$pid" "$started"; then echo "[dev.sh] stale admin PID file; no process stopped"; rm -f "$ADMIN_PID_FILE"; return 0; fi
  echo "[dev.sh] stopping managed admin $pid"
  kill "$pid"
  for i in {1..50}; do is_admin_managed "$pid" "$started" || { rm -f "$ADMIN_PID_FILE"; return 0; }; sleep 0.1; done
  echo "[dev.sh] admin did not stop; PID file retained" >&2
  return 1
}

start_admin() {
  # 已运行的项目 Admin 可以直接复用，不打断浏览器和其他 Vite 实例。
  if [[ -f "$ADMIN_PID_FILE" ]]; then
    local current_pid current_start
    current_pid="$(sed -n '1p' "$ADMIN_PID_FILE")"
    current_start="$(sed -n '2p' "$ADMIN_PID_FILE")"
    if is_admin_managed "$current_pid" "$current_start"; then
      wait_admin "$current_pid" "$current_start"
      return
    fi
  fi
  [[ -f "$ADMIN_VITE" ]] || { echo "[dev.sh] admin dependencies missing; install them in $ADMIN_DIR" >&2; return 1; }
  cd "$ADMIN_DIR"
  run_detached node "$ADMIN_VITE" --host 0.0.0.0 --port 5173 </dev/null >"$ADMIN_LOG" 2>&1 &
  local pid=$! started
  started="$(ps -p "$pid" -o lstart= 2>/dev/null || true)"
  if [[ -z "$started" ]]; then echo "[dev.sh] admin failed to launch; see $ADMIN_LOG" >&2; return 1; fi
  printf '%s\n%s\n' "$pid" "$started" >"$ADMIN_PID_FILE"
  sleep 0.2
  wait_admin "$pid" "$started"
}

wait_admin() {
  local pid="$1" started="$2" i
  for i in {1..30}; do
    if ! is_admin_managed "$pid" "$started"; then
      echo "[dev.sh] admin exited; see $ADMIN_LOG" >&2
      return 1
    fi
    local port
    port="$(lsof -nP -a -p "$pid" -iTCP -sTCP:LISTEN -Fn 2>/dev/null | sed -n 's/^n.*://p' || true)"
    if [[ "$port" =~ ^[0-9]+$ ]]; then
      echo "[dev.sh] admin listening on $port (PID $pid)"
      return 0
    fi
    sleep 1
  done
  echo "[dev.sh] admin startup timed out; see $ADMIN_LOG" >&2
  return 1
}

case "${1:-start}" in
  start) start_admin; start_backend ;;
  admin) start_admin ;;
  backend) stop_backend; start_backend ;;
  stop) stop_admin; stop_backend ;;
  *) echo "usage: ./dev.sh [start|backend|admin|stop]" >&2; exit 1 ;;
esac
