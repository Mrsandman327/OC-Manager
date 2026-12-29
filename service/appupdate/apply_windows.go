//go:build windows

package appupdate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// writeApplyScript 生成 Windows 替换脚本（cmd）：
// 等旧进程退出 → 再等句柄/单实例锁释放 → 备份旧 exe → 替换 → 跑新 exe --version 校验
// → 启动新 exe（检测进程是否存活，失败重试）；任一步失败恢复 .bak 并启动旧版。
//
// 脚本所有步骤都会写入 <updateDir>\apply-update.log，方便排查重启失败问题；
// 脚本注释与日志使用 ASCII，避免 cmd 代码页差异导致中文解析问题。
// 脚本内路径含 % 时按批处理转义为 %%。
func writeApplyScript(oldExe, newExe, bakPath, expectVersion string) (string, error) {
	dir := filepath.Dir(oldExe)
	scriptDir := filepath.Join(dir, updateDirName)
	scriptPath := filepath.Join(scriptDir, "apply-update.cmd")
	verFile := filepath.Join(scriptDir, "verify.txt")
	logFile := filepath.Join(scriptDir, "apply-update.log")
	q := func(s string) string { return strings.ReplaceAll(s, "%", "%%") }
	script := fmt.Sprintf(`@echo off
setlocal enableextensions
cd /d "%s"
set "PID=%d"
set "OLD=%s"
set "NEW=%s"
set "BAK=%s"
set "VERFILE=%s"
set "EXPECT=%s"
set "LOG=%s"
set "EXENAME=%s"
echo [%%time%%] start pid=%%PID%% >> "%%LOG%%"
rem Wait for old process to exit (max 60 seconds)
set /a WAIT=0
:waitpid
tasklist /FI "PID eq %%PID%%" /NH 2>nul | find "%%PID%%" >nul
if errorlevel 1 goto oldgone
set /a WAIT+=1
if %%WAIT%% GEQ 60 goto oldgone_timeout
ping -n 2 127.0.0.1 >nul
goto waitpid
:oldgone_timeout
echo [%%time%%] wait timeout after %%WAIT%% checks, continue anyway >> "%%LOG%%"
goto backup_begin
:oldgone
echo [%%time%%] old process gone after %%WAIT%% checks >> "%%LOG%%"
:backup_begin
rem Give file handles and single-instance locks time to be released
ping -n 2 127.0.0.1 >nul
rem Backup old exe with retries
set /a TRIES=0
:backup
if not exist "%%OLD%%" goto move_new
if exist "%%BAK%%" del /f /q "%%BAK%%" >nul 2>nul
move /y "%%OLD%%" "%%BAK%%" >nul 2>nul
if not errorlevel 1 goto move_new
set /a TRIES+=1
if %%TRIES%% GEQ 10 goto backup_failed
ping -n 2 127.0.0.1 >nul
goto backup
:backup_failed
echo [%%time%%] backup failed after %%TRIES%% tries >> "%%LOG%%"
rem Old exe still locked (old process may still be running); bring a process back if possible
set /a START_TRIES=0
:start_after_backup
start "" "%%OLD%%"
ping -n 3 127.0.0.1 >nul
tasklist /FI "IMAGENAME eq %%EXENAME%%" /NH 2>nul | find /I "%%EXENAME%%" >nul
if not errorlevel 1 exit /b 1
set /a START_TRIES+=1
if %%START_TRIES%% GEQ 3 exit /b 1
goto start_after_backup
:move_new
set /a TRIES=0
:move_new_retry
if not exist "%%NEW%%" goto rollback
move /y "%%NEW%%" "%%OLD%%" >nul 2>nul
if not errorlevel 1 goto verify
set /a TRIES+=1
if %%TRIES%% GEQ 10 goto rollback
ping -n 2 127.0.0.1 >nul
goto move_new_retry
:verify
echo [%%time%%] replaced, verifying version >> "%%LOG%%"
"%%OLD%%" --version > "%%VERFILE%%" 2>nul
set "GOT="
set /p GOT=<"%%VERFILE%%"
del /f /q "%%VERFILE%%" >nul 2>nul
if /I not "%%GOT%%"=="%%EXPECT%%" goto rollback
echo [%%time%%] verified %%GOT%% >> "%%LOG%%"
rem Start new version: check process is alive, retry if single-instance lock was not released yet
set /a START_TRIES=0
:start_new
start "" "%%OLD%%"
ping -n 3 127.0.0.1 >nul
tasklist /FI "IMAGENAME eq %%EXENAME%%" /NH 2>nul | find /I "%%EXENAME%%" >nul
if not errorlevel 1 goto started
set /a START_TRIES+=1
if %%START_TRIES%% GEQ 3 goto start_failed
goto start_new
:started
echo [%%time%%] started new version (retries=%%START_TRIES%%) >> "%%LOG%%"
exit /b 0
:start_failed
echo [%%time%%] new version failed to stay up >> "%%LOG%%"
:rollback
echo [%%time%%] rollback triggered >> "%%LOG%%"
if exist "%%BAK%%" (
  if exist "%%OLD%%" del /f /q "%%OLD%%" >nul 2>nul
  move /y "%%BAK%%" "%%OLD%%" >nul 2>nul
)
if not exist "%%OLD%%" exit /b 1
set /a START_TRIES=0
:start_old
start "" "%%OLD%%"
ping -n 3 127.0.0.1 >nul
tasklist /FI "IMAGENAME eq %%EXENAME%%" /NH 2>nul | find /I "%%EXENAME%%" >nul
if not errorlevel 1 exit /b 1
set /a START_TRIES+=1
if %%START_TRIES%% GEQ 3 exit /b 1
goto start_old
`, q(dir), os.Getpid(), q(oldExe), q(newExe), q(bakPath), q(verFile), q(expectVersion), q(logFile), q(filepath.Base(oldExe)))
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		return "", err
	}
	return scriptPath, nil
}

// launchApplyScript 以隐藏窗口、独立进程组启动替换脚本（父进程随后退出，脚本继续运行）。
func launchApplyScript(scriptPath string) error {
	// 用 call 包一层，避免脚本路径含空格时 cmd /c 的引号剥离规则导致找不到脚本。
	cmd := exec.Command("cmd.exe", "/c", "call", scriptPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x00000200, // CREATE_NEW_PROCESS_GROUP
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}
