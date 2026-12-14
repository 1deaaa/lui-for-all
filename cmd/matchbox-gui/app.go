//go:build gui

package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/matchbox"
)

// UI 聚合管理台的全部状态与控件。所有写操作都经由 u.mgr，
// 与 HTTP 服务共用同一份配置快照。
type UI struct {
	app  fyne.App
	win  fyne.Window
	mgr  *matchbox.Manager
	llm  *llm.Client
	http *http.Client

	mu              sync.Mutex
	platforms       []matchbox.PlatformView
	currentPlatform int64
	models          []matchbox.Model
	selectedModel   int64
	probed          []llm.ProbedModel
	selectedProbe   string
	filter          string
	probeCache      map[string][]llm.ProbedModel
	usageRows       []matchbox.UserUsageRow
	selectedUserID  string
	usageSortBy     string
	usageSortDesc   bool
	logs            strings.Builder

	platformSelect *widget.Select
	currentURL     *widget.Label
	urlEntry       *widget.Entry
	keyEntry       *widget.Entry
	modelList      *widget.List
	probeList      *widget.List
	filterEntry    *widget.Entry
	usageTable     *widget.Table
	statusLabel    *widget.Label
	logEntry       *widget.Entry
	tabs           *container.AppTabs
	dlg            *dialog.CustomDialog
	darkTheme      bool
}

func newUI(a fyne.App, w fyne.Window, mgr *matchbox.Manager) *UI {
	h := &http.Client{Timeout: 90 * time.Second}
	return &UI{
		app: a, win: w, mgr: mgr, llm: llm.NewClient(), http: h,
		probeCache:  map[string][]llm.ProbedModel{},
		usageSortBy: "user_id",
	}
}

func (u *UI) build() {
	u.app.Settings().SetTheme(theme.LightTheme())
	u.statusLabel = widget.NewLabel("等待初始化配置环境")
	u.statusLabel.Wrapping = fyne.TextWrapWord
	u.platformSelect = widget.NewSelect([]string{}, u.onPlatformSelected)
	u.platformSelect.PlaceHolder = "选择平台"
	u.currentURL = widget.NewLabel("-")
	u.currentURL.Wrapping = fyne.TextWrapWord
	u.urlEntry = widget.NewEntry()
	u.urlEntry.SetPlaceHolder("https://api.example.com/v1")
	u.keyEntry = widget.NewPasswordEntry()
	u.keyEntry.SetPlaceHolder("留空表示不修改")
	u.filterEntry = widget.NewEntry()
	u.filterEntry.SetPlaceHolder("输入关键字实时筛选")
	u.filterEntry.OnChanged = func(s string) {
		u.filter = s
		u.refreshProbeList()
	}
	u.modelList = widget.NewList(
		func() int { return len(u.models) },
		func() fyne.CanvasObject { return widget.NewLabel("") },
		func(id widget.ListItemID, obj fyne.CanvasObject) {
			if id >= len(u.models) {
				return
			}
			m := u.models[id]
			tag := ""
			if m.IsEmbeddingModel() {
				tag = " [EMB]"
			}
			obj.(*widget.Label).SetText(fmt.Sprintf("%s%s → %s", m.EffectiveDisplayName(), tag, m.ModelName))
		},
	)
	u.modelList.OnSelected = func(id widget.ListItemID) {
		if int(id) < len(u.models) {
			u.selectedModel = u.models[id].ID
		}
	}
	u.probeList = widget.NewList(
		func() int { return len(u.filteredProbed()) },
		func() fyne.CanvasObject { return widget.NewLabel("") },
		func(id widget.ListItemID, obj fyne.CanvasObject) {
			items := u.filteredProbed()
			if id >= len(items) {
				return
			}
			m := items[id]
			obj.(*widget.Label).SetText(fmt.Sprintf("%s  [ctx=%d out=%d]", m.ID, m.MaxContextTokens, m.MaxOutputTokens))
		},
	)
	u.probeList.OnSelected = func(id widget.ListItemID) {
		items := u.filteredProbed()
		if int(id) < len(items) {
			u.selectedProbe = items[id].ID
		}
	}
	u.usageTable = widget.NewTable(
		func() (int, int) { return len(u.usageRows) + 1, 8 },
		func() fyne.CanvasObject { return widget.NewLabel("") },
		func(id widget.TableCellID, obj fyne.CanvasObject) {
			label := obj.(*widget.Label)
			if id.Row == 0 {
				label.SetText(usageColumns[id.Col])
				label.TextStyle = fyne.TextStyle{Bold: true}
				return
			}
			label.TextStyle = fyne.TextStyle{}
			row := u.usageRows[id.Row-1]
			label.SetText(usageCell(row, id.Col))
		},
	)
	for i := range usageColumns {
		u.usageTable.SetColumnWidth(i, 110)
	}
	u.usageTable.OnSelected = func(id widget.TableCellID) {
		row := id.Row - 1
		if id.Row > 0 && row < len(u.usageRows) {
			u.selectedUserID = u.usageRows[row].UserID
		}
	}
	u.logEntry = widget.NewMultiLineEntry()
	u.logEntry.Wrapping = fyne.TextWrapWord
	u.logEntry.Disable()
	u.tabs = container.NewAppTabs(
		container.NewTabItem("已配置模型", u.buildModelTab()),
		container.NewTabItem("模型探测", u.buildProbeTab()),
	)

	header := u.buildHeader()
	left := container.NewVSplit(u.buildPlatformPanel(), u.buildUsagePanel())
	left.Offset = 0.36
	right := container.NewVSplit(u.tabs, u.buildLogPanel())
	right.Offset = 0.7
	split := container.NewHSplit(left, right)
	split.Offset = 0.46
	u.win.SetContent(container.NewBorder(header, nil, nil, nil, split))
}

var usageColumns = []string{"用户 ID", "调用", "总 Token", "Prompt", "Completion", "站长付费", "用户自费", "错误"}

func usageCell(r matchbox.UserUsageRow, col int) string {
	switch col {
	case 0:
		return r.UserID
	case 1:
		return fmt.Sprint(r.Requests)
	case 2:
		return formatTokens(r.TotalTokens)
	case 3:
		return formatTokens(r.PromptTokens)
	case 4:
		return formatTokens(r.CompletionTokens)
	case 5:
		return formatTokens(r.SysPaidTokens)
	case 6:
		return formatTokens(r.SelfPaidTokens)
	default:
		return fmt.Sprint(r.Errors)
	}
}

// formatTokens 复刻 Tkinter 版 _fmt_tokens 的 K/M 三位小数格式化。
func formatTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.3fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.3fK", float64(n)/1_000)
	default:
		return fmt.Sprint(n)
	}
}

func (u *UI) buildHeader() fyne.CanvasObject {
	title := widget.NewLabelWithStyle("火柴Agent网关 · LLM 配置台", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	subtitle := widget.NewLabel("为 Agent 场景打造的轻量化配置工作台，集中管理平台、模型、用途与配额。")
	buttons := container.NewGridWithColumns(4,
		widget.NewButton("刷新配置", func() { u.refreshAll(); u.log("已从配置中心刷新") }),
		widget.NewButton("从配置文件重置", u.reloadFromYAML),
		widget.NewButton("导出到配置文件", u.exportToYAML),
		widget.NewButton("设置主密钥", func() { u.promptMasterKey(false, "") }),
		widget.NewButton("系统用途管理", u.openUsageSlotDialog),
		widget.NewButton("用户配额管理", func() { u.openQuotaDialog("") }),
		widget.NewButton("主题", u.toggleTheme),
		widget.NewButton("清空日志", u.clearLog),
	)
	return container.NewVBox(title, subtitle, u.statusLabel, widget.NewSeparator(), buttons)
}

func (u *UI) toggleTheme() {
	u.darkTheme = !u.darkTheme
	if u.darkTheme {
		u.app.Settings().SetTheme(theme.DarkTheme())
		u.log("已切换深色主题")
	} else {
		u.app.Settings().SetTheme(theme.LightTheme())
		u.log("已切换浅色主题")
	}
}

func (u *UI) buildLogPanel() fyne.CanvasObject {
	head := widget.NewLabelWithStyle("操作日志", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	clear := widget.NewButton("清空", u.clearLog)
	return container.NewBorder(container.NewBorder(nil, nil, head, clear), nil, nil, nil, u.logEntry)
}

func (u *UI) clearLog() {
	u.mu.Lock()
	u.logs.Reset()
	u.mu.Unlock()
	u.logEntry.SetText("")
}

// log 线程安全地追加操作日志（后台 goroutine 也可调用）。
func (u *UI) log(msg string) {
	timestamp := time.Now().Format("15:04:05")
	u.mu.Lock()
	u.logs.WriteString("[" + timestamp + "] " + msg + "\n")
	text := u.logs.String()
	u.mu.Unlock()
	fyne.Do(func() {
		u.logEntry.SetText(text)
		u.logEntry.CursorRow = strings.Count(text, "\n")
	})
}

// runAsync 在后台执行耗时操作并在主线程刷新，避免 GUI 冻结（原版用 threading.Thread）。
func (u *UI) runAsync(name string, fn func() (string, error)) {
	u.log(name + " 开始…")
	go func() {
		msg, err := fn()
		fyne.Do(func() {
			if err != nil {
				u.log(name + " 失败：" + err.Error())
				dialog.ShowError(err, u.win)
				return
			}
			if msg != "" {
				u.log(name + " 完成：" + msg)
			} else {
				u.log(name + " 完成")
			}
			u.refreshAll()
		})
	}()
}

// bootstrap 复刻原版启动自检顺序：主密钥检查 → 载入配置。
func (u *UI) bootstrap() {
	if status := u.mgr.MasterKeyStatus(); !status["has_active_key"].(bool) {
		u.log("未检测到 LLM_KEY 主密钥，需要设置后才能保存 API Key")
		u.promptMasterKey(true, "")
	}
	u.refreshAll()
}

// promptMasterKey 设置/轮换主密钥；失败时提示旧密钥迁移或确认清除历史密钥。
func (u *UI) promptMasterKey(requireSuccess bool, oldKey string) {
	keyEntry := widget.NewPasswordEntry()
	oldEntry := widget.NewPasswordEntry()
	allowClear := widget.NewCheck("确认清除无法解密的历史密钥", nil)
	items := []*widget.FormItem{widget.NewFormItem("新主密钥（至少 8 位）", keyEntry)}
	if oldKey != "" || requireSuccess {
		items = append(items,
			widget.NewFormItem("旧主密钥（迁移历史密钥时填写）", oldEntry),
			widget.NewFormItem("", allowClear),
		)
	}
	title := "设置主密钥"
	if requireSuccess {
		title = "必须设置主密钥"
	}
	d := dialog.NewForm(title, "确定", "取消", items, func(ok bool) {
		if !ok {
			if requireSuccess {
				dialog.ShowInformation("未完成主密钥设置", "管理台将退出。", u.win)
				u.win.Close()
			}
			return
		}
		key := keyEntry.Text
		if len(key) < matchbox.MinMasterKeyLength {
			dialog.ShowError(fmt.Errorf("LLM_KEY 不能为空且长度必须 >= %d", matchbox.MinMasterKeyLength), u.win)
			if requireSuccess {
				u.promptMasterKey(true, oldKey)
			}
			return
		}
		report, err := u.mgr.SetMasterKey(key, oldEntry.Text, allowClear.Checked)
		if err != nil {
			dialog.ShowError(err, u.win)
			u.log("主密钥轮换失败：" + err.Error())
			u.promptMasterKey(requireSuccess, key)
			return
		}
		u.log(fmt.Sprintf("主密钥已更新：迁移 %d 项 / 明文加密 %d 项 / 清除 %d 项",
			report.RotatedWithOldKey, report.EncryptedPlaintext, report.ClearedUnrecoverable))
		u.refreshAll()
	}, u.win)
	d.Resize(fyne.NewSize(480, 240))
	d.Show()
}

// refreshAll 重新从 Manager 拉取全部数据并刷新所有控件。
func (u *UI) refreshAll() {
	u.platforms = u.mgr.Platforms(false, true)
	names := make([]string, 0, len(u.platforms))
	for _, p := range u.platforms {
		names = append(names, p.Name)
	}
	u.platformSelect.Options = names
	if u.currentPlatform == 0 && len(u.platforms) > 0 {
		u.currentPlatform = u.platforms[0].ID
	}
	if u.currentPlatform > 0 {
		if p, err := u.mgr.GetPlatform(u.currentPlatform); err == nil {
			u.platformSelect.SetSelected(p.Name)
			u.currentURL.SetText(p.BaseURL)
			u.urlEntry.SetText(p.BaseURL)
			if key, ok := u.mgr.DecryptedPlatformKey(p.ID); ok {
				u.keyEntry.SetText(key)
			} else {
				u.keyEntry.SetText("")
			}
		}
	}
	u.models = u.mgr.Models(u.currentPlatform, false)
	u.modelList.Refresh()
	u.refreshProbeList()
	u.usageRows = u.mgr.UsersUsageOverview()
	sort.SliceStable(u.usageRows, func(i, j int) bool {
		a, b := u.usageCellValue(u.usageRows[i], u.usageSortBy), u.usageCellValue(u.usageRows[j], u.usageSortBy)
		if u.usageSortDesc {
			return a > b
		}
		return a < b
	})
	u.usageTable.Refresh()
	modelCount := 0
	for _, p := range u.platforms {
		modelCount += p.ModelCount
	}
	current := "-"
	keyState := "未保存"
	for _, p := range u.platforms {
		if p.ID == u.currentPlatform {
			current = p.Name
			keyState = map[string]string{"ready": "已保存", "empty": "未保存", "unreadable": "主密钥不匹配"}[p.KeyState]
		}
	}
	u.statusLabel.SetText(fmt.Sprintf("已加载 %d 个平台 / %d 个模型 · 当前平台：%s · API Key %s",
		len(u.platforms), modelCount, current, keyState))
}

func (u *UI) usageCellValue(r matchbox.UserUsageRow, key string) string {
	switch key {
	case "requests":
		return fmt.Sprintf("%012d", r.Requests)
	case "tokens":
		return fmt.Sprintf("%012d", r.TotalTokens)
	default:
		return r.UserID
	}
}

func (u *UI) onPlatformSelected(name string) {
	for _, p := range u.platforms {
		if p.Name == name {
			u.currentPlatform = p.ID
			break
		}
	}
	u.selectedModel, u.selectedProbe = 0, ""
	u.refreshAll()
	// 切换平台自动探测一次（复刻 platform_panel.on_platform_selected）
	u.probeModels(true)
}

func (u *UI) filteredProbed() []llm.ProbedModel {
	if u.filter == "" {
		return u.probed
	}
	needle := strings.ToLower(u.filter)
	out := make([]llm.ProbedModel, 0, len(u.probed))
	for _, m := range u.probed {
		if strings.Contains(strings.ToLower(m.ID), needle) {
			out = append(out, m)
		}
	}
	return out
}

func (u *UI) refreshProbeList() {
	if u.probeList != nil {
		u.probeList.Refresh()
	}
}

func (u *UI) selectedPlatformView() (matchbox.PlatformView, bool) {
	for _, p := range u.platforms {
		if p.ID == u.currentPlatform {
			return p, true
		}
	}
	return matchbox.PlatformView{}, false
}

func (u *UI) selectedModelView() (matchbox.Model, bool) {
	for _, m := range u.models {
		if m.ID == u.selectedModel {
			return m, true
		}
	}
	return matchbox.Model{}, false
}
