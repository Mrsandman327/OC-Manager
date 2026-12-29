//go:build !windows

package appupdate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// writeApplyScript 生成 Unix 替换脚本（sh）：
// 等旧进程退出 → 再等句柄/单实例锁释放 → 备份旧 exe → 替换 → chmod +x
// → 跑新 exe --version 校验 → nohup 启动新 exe（检测进程是否存活，失败重试）；
// 任一步失败恢复 .bak 并启动旧版。全过程写入 <updateDir>/apply-update.log。
func writeApplyScript(oldExe, newExe, bakPath, expectVersion string) (string, error) {
	dir := filepath.Dir(oldExe)
	scriptDir := filepath.Join(dir, updateDirName)
	scriptPath := filepath.Join(scriptDir, "apply-update.sh")
	logPath := filepath.Join(scriptDir, "apply-update.log")
	// POSIX 单引号转义：' → '\''
	shq := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	script := fmt.Sprintf(`#!/bin/sh
PID=%d
OLD=%s
NEW=%s
BAK=%s
EXPECT=%s
DIR=%s
LOG=%s
log() { echo "[$(date '+%%H:%%M:%%S')] $*" >> "$LOG"; }
# 判断进程是否存活且不是僵尸（kill -0 对未回收的僵尸进程仍返回成功）
alive() {
  kill -0 "$1" 2>/dev/null || return 1
  st=$(ps -o stat= -p "$1" 2>/dev/null | tr -d ' ')
  # ps 不可用/无输出时保守视为存活；只有明确状态为 Z（僵尸）才判不存活
  [ -n "$st" ] || return 0
  [ "${st#Z}" = "$st" ]
}
log "start pid=$PID"
# 等待旧进程退出（最多 60 秒；alive 同时排除僵尸进程）
i=0
timed_out=0
while alive "$PID"; do
  i=$((i + 1))
  if [ "$i" -ge 60 ]; then
    timed_out=1
    break
  fi
  sleep 1
done
if [ "$timed_out" -eq 1 ]; then
  log "wait timeout after $i checks, continue anyway"
else
  log "old process gone after $i checks"
fi
# 给句柄/单实例锁释放留出时间
sleep 1
cd "$DIR" 2>/dev/null || true
# 备份旧 exe（失败重试，最多 10 次）
tries=0
while [ -f "$OLD" ] && [ "$tries" -lt 10 ]; do
  rm -f "$BAK" 2>/dev/null
  if mv -f "$OLD" "$BAK" 2>/dev/null; then
    break
  fi
  tries=$((tries + 1))
  sleep 1
done
if [ -f "$OLD" ]; then
  log "backup failed after $tries tries"
  nohup "$OLD" >/dev/null 2>&1 &
  exit 1
fi
log "backup ok (tries=$tries)"
# 移入新文件（失败重试，最多 10 次）
tries=0
ok=0
while [ "$tries" -lt 10 ]; do
  if [ -f "$NEW" ] && mv -f "$NEW" "$OLD" 2>/dev/null; then
    ok=1
    break
  fi
  tries=$((tries + 1))
  sleep 1
done
if [ "$ok" -eq 1 ]; then
  chmod +x "$OLD" 2>/dev/null
  # 与 Go 侧 probeAppVersion 口径一致：取最后一行最后一个字段、去 \r、去 v/V 前缀
  VER=$("$OLD" --version 2>/dev/null | tr -d '\r' | tail -n 1 | awk '{print $NF}' | sed 's/^[vV]//')
  if [ "$VER" = "$EXPECT" ]; then
    log "verified $VER"
    # 启动新版本：1 秒后进程仍存活视为成功，否则重试
    for t in 1 2 3; do
      nohup "$OLD" >/dev/null 2>&1 &
      pid=$!
      sleep 1
      if alive "$pid"; then
        log "started new version (try $t)"
        exit 0
      fi
    done
    log "new version failed to stay up"
  else
    log "verify failed: got=$VER expect=$EXPECT"
  fi
else
  log "replace failed after $tries tries"
fi
# 失败回滚：恢复备份并重启旧版（同样重试启动）
log "rollback triggered"
if [ -f "$BAK" ]; then
  rm -f "$OLD" 2>/dev/null
  mv -f "$BAK" "$OLD" 2>/dev/null
  chmod +x "$OLD" 2>/dev/null
fi
if [ -x "$OLD" ]; then
  for t in 1 2 3; do
    nohup "$OLD" >/dev/null 2>&1 &
    pid=$!
    sleep 1
    if alive "$pid"; then
      break
    fi
  done
fi
exit 1
`, os.Getpid(), shq(oldExe), shq(newExe), shq(bakPath), shq(expectVersion), shq(dir), shq(logPath))
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		return "", err
	}
	return scriptPath, nil
}

// launchApplyScript 以独立会话（Setsid）启动替换脚本：父进程退出后脚本继续运行。
func launchApplyScript(scriptPath string) error {
	cmd := exec.Command("/bin/sh", scriptPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}
