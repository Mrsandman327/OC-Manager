//go:build server

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"oc-manager/internal/logger"
	"oc-manager/internal/portable"
	"oc-manager/internal/singleinstance"
	"oc-manager/internal/versionutil"
	"oc-manager/service/tunnel"
)

// main 是纯服务版（-tags server）入口：不依赖 Wails / WebView，纯 Go 编译，
// 启动后通过内嵌前端提供的 Web 服务使用（浏览器访问 http://<host>:<port>）。
func main() {
	// --version：与桌面版保持一致，输出纯版本号后立即退出。
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version", "-version", "-v":
			fmt.Println(versionutil.Normalize(appVersion))
			return
		}
	}
	// 用返回值传退出码，不在流程里直接 os.Exit：
	// 这样 run 返回后所有 defer（实例锁释放、日志关闭、signal.Stop）都能执行。
	os.Exit(run())
}

// run 执行服务版主流程并返回进程退出码（0 正常退出，非 0 启动失败）。
func run() int {
	host := flag.String("host", defaultServerWebHost, "Web 服务监听地址")
	port := flag.Int("port", defaultServerWebPort, "Web 服务监听端口")
	password := flag.String("password", "", "访问口令；为空时自动生成并在启动后打印")
	flag.Parse()

	// 只有命令行显式传入的参数才覆盖配置文件；未传的沿用配置文件里的值。
	setFlags := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	logger.CreateSysLog()
	// CreateSysLog 失败时 logger.Log 为 nil，defer 里直接调用 Close 会 panic，这里加 nil 保护。
	defer func() {
		if logger.Log != nil {
			_ = logger.Log.Close()
		}
	}()

	// 便携数据目录：与桌面版完全一致，固定在 <exeDir>/agentdatas。
	if err := portable.Init(); err != nil {
		logger.Printf("[portable] 便携数据目录初始化失败: %v", err)
	}

	// 读取 Web 参数配置文件 <exeDir>/config/web-server.json。
	// 服务版自身更新后由替换脚本重启（不带命令行参数），靠这份文件保持
	// host/port/password/remoteAccess 与重启前一致。
	cfgPath := serverWebConfigPath()
	loaded, exists, err := loadServerWebConfig(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动失败：%v\n请修正或删除该文件后重试。\n", err)
		return 1
	}
	// 生效值 = 配置文件值（已补默认值）← 命令行显式覆盖
	eff := loaded
	if setFlags["host"] {
		eff.Host = strings.TrimSpace(*host)
	}
	if eff.Host == "" {
		eff.Host = defaultServerWebHost
	}
	if setFlags["port"] {
		eff.Port = *port
	}
	if eff.Port <= 0 || eff.Port > 65535 {
		fmt.Fprintf(os.Stderr, "启动失败：端口无效: %d（有效范围 1-65535）\n", eff.Port)
		return 2
	}
	if setFlags["password"] {
		eff.Password = *password
	}

	// 单实例锁：与桌面版共用 <exeDir>/agentdatas/runtime/oc-manager.lock，
	// 同一份数据目录下桌面版与服务版、或两个服务版之间都只能运行一个。
	instanceLock, err := singleinstance.Acquire(portable.Root())
	if err != nil {
		if errors.Is(err, singleinstance.ErrAlreadyRunning) {
			fmt.Fprintln(os.Stderr, "启动失败：已有 OC Manager 实例正在运行（同一数据目录只允许一个实例）。")
		} else {
			fmt.Fprintf(os.Stderr, "启动失败：无法获取单实例锁: %v\n", err)
		}
		return 1
	}
	defer instanceLock.Release()

	// 根 context：Ctrl+C / SIGTERM 或页面里触发退出时取消，统一走优雅退出流程。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	myApp := NewApp()
	// 页面内退出类 AppCall（如 ApplyAppUpdate）走同一套退出流程
	myApp.quitFn = cancel
	myApp.startBackground(ctx)

	// 页面 Web 服务口令：空则由 service/web 自动生成 16 位口令并在 result.Password 返回。
	myApp.webPasswordMu.Lock()
	myApp.webPassword = eff.Password
	myApp.webPasswordMu.Unlock()

	// 启动页面 Web 服务（复用桌面端的鉴权 / 会话 / SSE / 静态资源实现）。
	// net.Listen 失败（端口被其他程序占用、地址无效等）直接报错退出，不自动换端口。
	result := myApp.StartFrontendWeb(eff.Port, eff.Host)
	if result.Error != "" || !result.Running {
		msg := result.Error
		if msg == "" {
			msg = "未知错误"
		}
		fmt.Fprintf(os.Stderr, "启动失败：%s\n", msg)
		fmt.Fprintln(os.Stderr, "如端口被其他程序占用，请用 --port 指定其他端口后重试。")
		myApp.shutdownCleanup()
		return 1
	}

	// 把实际生效值写回配置文件：
	//   - 首次启动文件不存在 → 生成；
	//   - 口令为空被自动生成 → 写回，后续重启沿用同一口令；
	//   - 命令行传入了不同的 host/port/password → 更新文件。
	// 配置完全相同则不重写文件。
	finalCfg := loaded
	finalCfg.Host = eff.Host
	finalCfg.Port = eff.Port
	finalCfg.Password = result.Password
	if !exists || finalCfg != loaded {
		if err := saveServerWebConfig(cfgPath, finalCfg); err != nil {
			logger.Printf("[web-config] 保存 %s 失败: %v", cfgPath, err)
			fmt.Fprintf(os.Stderr, "警告：保存配置文件 %s 失败: %v\n", cfgPath, err)
		} else {
			logger.Printf("[web-config] 已保存 %s", cfgPath)
		}
	}

	fmt.Println("OC Manager 服务版已启动")
	fmt.Printf("访问地址：%s\n", result.URL)
	if result.Password != "" {
		fmt.Printf("访问口令：%s\n", result.Password)
	}
	// OpenCode 与桌面版一致：不随服务版启动自动拉起，由用户在 Web 页面中手动启动。

	// 默认自动启动远程访问（OpenTunnel 隧道）并在在线后打印远程访问地址。
	if eff.RemoteAccess {
		go announceRemoteAccess(ctx, myApp)
	}

	// 阻塞等待退出信号（Ctrl+C / SIGTERM / 页面内退出请求）。
	fmt.Println("按 Ctrl+C 停止服务。")
	<-ctx.Done()
	fmt.Println("正在停止 OC Manager 服务…")
	myApp.shutdownCleanup()
	fmt.Println("已停止。")
	return 0
}

// announceRemoteAccess 启动远程访问（OpenTunnel 隧道），在线后打印远程访问地址。
// 隧道是异步建立的：StartRemoteAccess 立即返回准备中状态，这里每秒轮询到
// online / error / stopped，然后打印地址或错误。
func announceRemoteAccess(ctx context.Context, app *App) {
	fmt.Println("远程访问：正在建立隧道…")
	st := app.StartRemoteAccess()
	if st.State == tunnel.StateError && st.Error != "" {
		fmt.Fprintf(os.Stderr, "远程访问失败：%s\n", st.Error)
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		st = app.GetRemoteAccessStatus()
		switch st.State {
		case tunnel.StateOnline:
			if st.URL != "" {
				fmt.Printf("远程访问地址：%s\n", st.URL)
			}
			return
		case tunnel.StateError:
			msg := st.Error
			if msg == "" {
				msg = "未知错误"
			}
			fmt.Fprintf(os.Stderr, "远程访问失败：%s\n", msg)
			return
		case tunnel.StateStopped:
			// 未启动或被停止（例如进程正在退出），不再等待
			return
		}
	}
}
