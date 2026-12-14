//go:build gui

package main

import (
	jsonv1 "encoding/json"
	"fmt"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"lui-for-all/backend/internal/matchbox"
)

// openUsageSlotDialog 复刻「系统模型与用途管理」：用途列表 + 新建/删除 + 平台/模型联动 + 保存绑定。
func (u *UI) openUsageSlotDialog() {
	slots := u.mgr.UsageSlots(matchbox.SystemUserID)
	slotNames := make([]string, 0, len(slots))
	for _, s := range slots {
		slotNames = append(slotNames, s.UsageKey+"  "+s.UsageLabel)
	}
	slotList := widget.NewList(
		func() int { return len(slots) },
		func() fyne.CanvasObject { return widget.NewLabel("") },
		func(id widget.ListItemID, obj fyne.CanvasObject) {
			if int(id) < len(slots) {
				obj.(*widget.Label).SetText(slots[id].UsageKey + "  " + slots[id].UsageLabel)
			}
		},
	)
	selectedSlot := -1
	slotList.OnSelected = func(id widget.ListItemID) { selectedSlot = int(id) }

	platformNames := []string{}
	platformIDs := map[string]int64{}
	for _, p := range u.platforms {
		platformNames = append(platformNames, p.Name)
		platformIDs[p.Name] = p.ID
	}
	platformSelect := widget.NewSelect(platformNames, nil)
	modelSelect := widget.NewSelect([]string{}, nil)
	modelIDs := map[string]int64{}
	refreshModels := func() {
		modelSelect.Options = []string{}
		modelIDs = map[string]int64{}
		pid := platformIDs[platformSelect.Selected]
		for _, m := range u.mgr.Models(pid, false) {
			text := m.EffectiveDisplayName() + " → " + m.ModelName
			modelSelect.Options = append(modelSelect.Options, text)
			modelIDs[text] = m.ID
		}
		modelSelect.Refresh()
	}
	platformSelect.OnChanged = func(string) { refreshModels() }

	keyEntry := widget.NewEntry()
	labelEntry := widget.NewEntry()
	newKey := widget.NewEntry()
	newLabel := widget.NewEntry()

	save := widget.NewButton("保存绑定配置", func() {
		if keyEntry.Text == "" {
			u.showError(fmt.Errorf("用途标识不能为空"))
			return
		}
		pid := platformIDs[platformSelect.Selected]
		mid := modelIDs[modelSelect.Selected]
		if pid == 0 || mid == 0 {
			u.showError(fmt.Errorf("请选择平台与模型"))
			return
		}
		if _, err := u.mgr.SaveSelection(matchbox.SystemUserID, keyEntry.Text, labelEntry.Text, pid, mid); err != nil {
			u.showError(err)
			return
		}
		u.log("已保存用途绑定：" + keyEntry.Text)
		u.dlg.Hide()
		u.refreshAll()
	})
	add := widget.NewButton("+ 新建用途", func() {
		if newKey.Text == "" {
			u.showError(fmt.Errorf("请输入用途标识"))
			return
		}
		if _, err := u.mgr.CreateUsageSlot(matchbox.SystemUserID, newKey.Text, newLabel.Text); err != nil {
			u.showError(err)
			return
		}
		u.log("新建用途：" + newKey.Text)
		u.dlg.Hide()
		u.openUsageSlotDialog()
	})
	remove := widget.NewButton("- 删除用途", func() {
		if selectedSlot < 0 || selectedSlot >= len(slots) {
			return
		}
		key := slots[selectedSlot].UsageKey
		if err := u.mgr.DeleteUsageSlot(matchbox.SystemUserID, key); err != nil {
			u.showError(err)
			return
		}
		u.log("删除用途：" + key)
		u.dlg.Hide()
		u.openUsageSlotDialog()
	})
	left := container.NewBorder(widget.NewLabel("用途列表 (Usage Slots)"),
		container.NewVBox(add, remove), nil, nil, slotList)
	right := widget.NewForm(
		widget.NewFormItem("用途标识 (Key)", keyEntry),
		widget.NewFormItem("显示名称 (Label)", labelEntry),
		widget.NewFormItem("选择平台", platformSelect),
		widget.NewFormItem("选择模型", modelSelect),
		widget.NewFormItem("新建用途 Key", newKey),
		widget.NewFormItem("新建用途 Label", newLabel),
	)
	content := container.NewBorder(nil, save, nil, nil,
		container.NewHSplit(left, container.NewVScroll(right)))
	u.dlg = dialog.NewCustom("系统模型与用途管理", "关闭", content, u.win)
	u.dlg.Resize(fyne.NewSize(940, 620))
	u.dlg.Show()
}

var quotaFields = []struct {
	label string
	get   func(*matchbox.QuotaPolicy) *int64
	set   func(*matchbox.QuotaPolicy, *int64)
}{
	{"sys_paid 窗口小时数", func(p *matchbox.QuotaPolicy) *int64 { return p.SysPaidWindowHours }, func(p *matchbox.QuotaPolicy, v *int64) { p.SysPaidWindowHours = v }},
	{"sys_paid 窗口 token 上限", func(p *matchbox.QuotaPolicy) *int64 { return p.SysPaidWindowTokenLimit }, func(p *matchbox.QuotaPolicy, v *int64) { p.SysPaidWindowTokenLimit = v }},
	{"sys_paid 窗口请求上限", func(p *matchbox.QuotaPolicy) *int64 { return p.SysPaidWindowRequestLimit }, func(p *matchbox.QuotaPolicy, v *int64) { p.SysPaidWindowRequestLimit = v }},
	{"sys_paid 总 token 上限", func(p *matchbox.QuotaPolicy) *int64 { return p.SysPaidTotalTokenLimit }, func(p *matchbox.QuotaPolicy, v *int64) { p.SysPaidTotalTokenLimit = v }},
	{"sys_paid 总请求上限", func(p *matchbox.QuotaPolicy) *int64 { return p.SysPaidTotalRequestLimit }, func(p *matchbox.QuotaPolicy, v *int64) { p.SysPaidTotalRequestLimit = v }},
	{"self_paid 窗口小时数", func(p *matchbox.QuotaPolicy) *int64 { return p.SelfPaidWindowHours }, func(p *matchbox.QuotaPolicy, v *int64) { p.SelfPaidWindowHours = v }},
	{"self_paid 窗口 token 上限", func(p *matchbox.QuotaPolicy) *int64 { return p.SelfPaidWindowTokenLimit }, func(p *matchbox.QuotaPolicy, v *int64) { p.SelfPaidWindowTokenLimit = v }},
	{"self_paid 窗口请求上限", func(p *matchbox.QuotaPolicy) *int64 { return p.SelfPaidWindowRequestLimit }, func(p *matchbox.QuotaPolicy, v *int64) { p.SelfPaidWindowRequestLimit = v }},
	{"self_paid 总 token 上限", func(p *matchbox.QuotaPolicy) *int64 { return p.SelfPaidTotalTokenLimit }, func(p *matchbox.QuotaPolicy, v *int64) { p.SelfPaidTotalTokenLimit = v }},
	{"self_paid 总请求上限", func(p *matchbox.QuotaPolicy) *int64 { return p.SelfPaidTotalRequestLimit }, func(p *matchbox.QuotaPolicy, v *int64) { p.SelfPaidTotalRequestLimit = v }},
}

// openQuotaDialog 复刻「用户配额管理」的 10 个策略字段与当前状态 JSON。
func (u *UI) openQuotaDialog(userID string) {
	userEntry := widget.NewEntry()
	userEntry.SetText(userID)
	entries := make([]*widget.Entry, len(quotaFields))
	items := make([]*widget.FormItem, 0, len(quotaFields)+1)
	items = append(items, widget.NewFormItem("用户 ID", userEntry))
	for i, f := range quotaFields {
		e := widget.NewEntry()
		e.SetPlaceHolder("留空表示不限制")
		entries[i] = e
		items = append(items, widget.NewFormItem(f.label, e))
	}
	status := widget.NewMultiLineEntry()
	status.SetMinRowsVisible(8)
	status.Disable()
	load := func() {
		uid := strings.TrimSpace(userEntry.Text)
		if uid == "" {
			return
		}
		p := u.mgr.QuotaPolicyFor(uid)
		for i, f := range quotaFields {
			v := f.get(&p)
			if v == nil {
				entries[i].SetText("")
			} else {
				entries[i].SetText(strconv.FormatInt(*v, 10))
			}
		}
		// 导出给人看，保留 v1 的 MarshalIndent（v2 无缩进封装）。
		raw, _ := jsonv1.MarshalIndent(u.mgr.QuotaStatusFor(uid), "", "  ")
		status.SetText(string(raw))
	}
	save := widget.NewButton("保存", func() {
		uid := strings.TrimSpace(userEntry.Text)
		if uid == "" {
			u.showError(fmt.Errorf("用户 ID 不能为空"))
			return
		}
		p := matchbox.QuotaPolicy{UserID: uid}
		for i, f := range quotaFields {
			text := strings.TrimSpace(entries[i].Text)
			if text == "" {
				continue
			}
			v, err := strconv.ParseInt(text, 10, 64)
			if err != nil {
				u.showError(fmt.Errorf("%s 必须是整数", f.label))
				return
			}
			f.set(&p, new(v)) // Go 1.26 new(expr)
		}
		if _, err := u.mgr.SaveQuotaPolicy(p); err != nil {
			u.showError(err)
			return
		}
		u.log("已保存用户配额：" + uid)
		load()
	})
	clear := widget.NewButton("清空", func() {
		uid := strings.TrimSpace(userEntry.Text)
		if uid == "" {
			return
		}
		if err := u.mgr.ClearQuotaPolicy(uid); err != nil {
			u.showError(err)
			return
		}
		u.log("已清空用户配额：" + uid)
		load()
	})
	buttons := container.NewGridWithColumns(3, loadBtn(load), save, clear)
	content := container.NewBorder(nil, buttons, nil, nil,
		container.NewHSplit(container.NewVScroll(widget.NewForm(items...)), container.NewVScroll(status)))
	u.dlg = dialog.NewCustom("用户配额管理", "关闭", content, u.win)
	u.dlg.Resize(fyne.NewSize(960, 720))
	u.dlg.Show()
	load()
}

func loadBtn(fn func()) *widget.Button { return widget.NewButton("加载", fn) }

// openUserDetail 复刻「用户详情」：4 个摘要块 + 按模型明细 8 列 + 编辑额度。
func (u *UI) openUserDetail(userID string) {
	total := u.mgr.UsageTotal(userID)
	rows := u.mgr.UsageByModel(userID)
	summary := widget.NewLabel(fmt.Sprintf(
		"总请求 %d    总 Token %s    错误 %d    涉及模型 %d    近 24h %s token",
		total.Requests, formatTokens(total.Tokens), total.Errors, len(rows),
		formatTokens(u.mgr.UsageLast24h(userID).Tokens)))
	summary.Wrapping = fyne.TextWrapWord
	table := widget.NewTable(
		func() (int, int) { return len(rows) + 1, 8 },
		func() fyne.CanvasObject { return widget.NewLabel("") },
		func(id widget.TableCellID, obj fyne.CanvasObject) {
			label := obj.(*widget.Label)
			heads := []string{"平台", "模型", "调用", "总 Token", "Prompt", "Completion", "成功", "错误"}
			if id.Row == 0 {
				label.SetText(heads[id.Col])
				label.TextStyle = fyne.TextStyle{Bold: true}
				return
			}
			label.TextStyle = fyne.TextStyle{}
			r := rows[id.Row-1]
			values := []string{
				r.Platform, r.Model, fmt.Sprint(r.Requests), formatTokens(r.TotalTokens),
				formatTokens(r.PromptTokens), formatTokens(r.CompletionTokens),
				fmt.Sprint(r.Success), fmt.Sprint(r.Errors),
			}
			label.SetText(values[id.Col])
		},
	)
	for i := 0; i < 8; i++ {
		table.SetColumnWidth(i, 110)
	}
	edit := widget.NewButton("编辑额度", func() {
		u.dlg.Hide()
		u.openQuotaDialog(userID)
	})
	content := container.NewBorder(summary, edit, nil, nil, table)
	u.dlg = dialog.NewCustom("用户详情 · "+userID, "关闭", content, u.win)
	u.dlg.Resize(fyne.NewSize(920, 600))
	u.dlg.Show()
}
