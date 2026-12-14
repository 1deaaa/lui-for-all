//go:build gui

// Command matchbox-gui 是 LLM 网关的桌面管理台（Fyne 实现）。
//
// 构建：go build -tags gui ./cmd/matchbox-gui
// 运行：matchbox-gui [--home <AGENT_MATCHBOX_HOME>]
//
// 默认构建不带 gui tag，因此服务器与 CI 不会链接任何 GUI/OpenGL 依赖。
// 与 Python/Tkinter 版的关键差异：GUI 不再直接操作 SQLite，而是与 HTTP 服务
// 共用同一个 matchbox.Manager，天然避免双写漂移。
package main

import (
	"fmt"
	"os"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"

	"lui-for-all/backend/internal/matchbox"
)

const windowTitle = "火柴Agent网关 · LLM 配置台"

func main() {
	home := ""
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		if args[i] == "--home" && i+1 < len(args) {
			home = args[i+1]
			i++
		}
	}
	paths := matchbox.ResolvePaths(home)
	mgr, err := matchbox.New(matchbox.Options{Paths: paths, MasterKey: os.Getenv("LLM_KEY")})
	if err != nil {
		fmt.Fprintln(os.Stderr, "无法打开配置中心:", err)
		os.Exit(1)
	}
	defer func() { _ = mgr.Close() }()
	if err := mgr.InitializeDefaults(); err != nil {
		fmt.Fprintln(os.Stderr, "初始化默认配置失败:", err)
		os.Exit(1)
	}

	a := app.NewWithID("lui.matchbox.gui")
	w := a.NewWindow(windowTitle)
	ui := newUI(a, w, mgr)
	ui.build()
	w.Resize(fyne.NewSize(1360, 820))
	w.SetMaster()
	w.CenterOnScreen()
	w.SetCloseIntercept(func() {
		_ = mgr.SaveStateFile()
		w.Close()
	})
	ui.bootstrap()
	w.ShowAndRun()
}
