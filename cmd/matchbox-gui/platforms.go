//go:build gui

package main

import (
	"fmt"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"lui-for-all/backend/internal/matchbox"
)

// buildPlatformPanel 复刻 Tkinter「平台配置」LabelFrame 的全部控件与操作。
func (u *UI) buildPlatformPanel() fyne.CanvasObject {
	form := widget.NewForm(
		widget.NewFormItem("平台", u.platformSelect),
		widget.NewFormItem("当前 URL", u.currentURL),
		widget.NewFormItem("编辑 URL", u.urlEntry),
		widget.NewFormItem("API Key", u.keyEntry),
	)
	saveURL := widget.NewButton("保存 URL", func() {
		if u.currentPlatform == 0 {
			return
		}
		raw := u.urlEntry.Text
		if _, err := u.mgr.UpdatePlatform(u.currentPlatform, matchbox.PlatformPatch{BaseURL: new(raw)}); err != nil {
			u.showError(err)
			return
		}
		u.invalidateProbeCache()
		u.log("已保存 Base URL：" + raw)
		u.refreshAll()
	})
	saveKey := widget.NewButton("保存 Key", func() {
		if u.currentPlatform == 0 {
			return
		}
		if err := u.mgr.SetPlatformAPIKey(u.currentPlatform, u.keyEntry.Text); err != nil {
			u.showError(err)
			return
		}
		u.invalidateProbeCache()
		u.log("API Key 已加密保存")
		u.refreshAll()
	})
	row1 := container.NewGridWithColumns(2, saveURL, saveKey,
		widget.NewButton("新增平台", u.addPlatformDialog),
		widget.NewButton("平台改名", u.renamePlatformDialog))
	row2 := container.NewGridWithColumns(3,
		widget.NewButton("删除平台", u.deletePlatform),
		widget.NewButton("设为默认平台", u.setDefaultPlatform),
		widget.NewButton("改名/URL 校验", func() {
			p, ok := u.selectedPlatformView()
			if !ok {
				return
			}
			clean, err := matchbox.NormalizeBaseURL(u.urlEntry.Text)
			if err != nil {
				u.showError(err)
				return
			}
			dialog.ShowInformation("URL 校验通过", p.Name+" → "+clean, u.win)
		}))
	head := widget.NewLabelWithStyle("平台配置", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	return container.NewBorder(container.NewVBox(head, widget.NewSeparator()), nil, nil, nil,
		container.NewVBox(form, row1, row2))
}

func (u *UI) addPlatformDialog() {
	name := widget.NewEntry()
	name.SetPlaceHolder("例如：OpenAI")
	base := widget.NewEntry()
	base.SetText("https://api.example.com/v1")
	key := widget.NewPasswordEntry()
	d := dialog.NewForm("添加新平台", "确定", "取消", []*widget.FormItem{
		widget.NewFormItem("平台名称", name),
		widget.NewFormItem("Base URL", base),
		widget.NewFormItem("API Key（可选）", key),
	}, func(ok bool) {
		if !ok {
			return
		}
		p, err := u.mgr.AddPlatform(name.Text, base.Text, key.Text)
		if err != nil {
			u.showError(err)
			return
		}
		u.currentPlatform = p.ID
		u.log("新增平台：" + p.Name + " " + p.BaseURL)
		u.refreshAll()
	}, u.win)
	d.Resize(fyne.NewSize(520, 260))
	d.Show()
}

func (u *UI) renamePlatformDialog() {
	p, ok := u.selectedPlatformView()
	if !ok {
		return
	}
	entry := widget.NewEntry()
	entry.SetText(p.Name)
	d := dialog.NewForm("平台改名", "保存", "取消", []*widget.FormItem{
		widget.NewFormItem("新名称", entry),
	}, func(confirmed bool) {
		if !confirmed {
			return
		}
		if _, err := u.mgr.RenamePlatform(p.ID, entry.Text); err != nil {
			u.showError(err)
			return
		}
		u.invalidateProbeCache()
		u.log("平台改名：" + p.Name + " → " + entry.Text)
		u.refreshAll()
	}, u.win)
	d.Show()
}

func (u *UI) deletePlatform() {
	p, ok := u.selectedPlatformView()
	if !ok {
		return
	}
	dialog.ShowConfirm("确认删除", "确定软禁用平台「"+p.Name+"」吗？其下模型仍保留但不可选。", func(yes bool) {
		if !yes {
			return
		}
		if err := u.mgr.DisablePlatform(p.ID); err != nil {
			u.showError(err)
			return
		}
		u.currentPlatform = 0
		u.invalidateProbeCache()
		u.log("已禁用平台：" + p.Name)
		u.refreshAll()
	}, u.win)
}

func (u *UI) setDefaultPlatform() {
	p, ok := u.selectedPlatformView()
	if !ok {
		return
	}
	dialog.ShowConfirm("确认", "把「"+p.Name+"」设为默认平台？排序将重新排列。", func(yes bool) {
		if !yes {
			return
		}
		if err := u.mgr.SetDefaultPlatform(p.ID); err != nil {
			u.showError(err)
			return
		}
		u.log("已设为默认平台：" + p.Name)
		u.refreshAll()
	}, u.win)
}

// buildUsagePanel 复刻「用户调用总览」8 列表格与列头排序、双击详情。
func (u *UI) buildUsagePanel() fyne.CanvasObject {
	head := widget.NewLabelWithStyle("用户调用总览（选中行可查看详情与设置配额）", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	sortBtn := widget.NewButton("切换排序", func() {
		switch u.usageSortBy {
		case "user_id":
			u.usageSortBy = "tokens"
		case "tokens":
			u.usageSortBy = "requests"
		default:
			u.usageSortBy = "user_id"
		}
		u.usageSortDesc = !u.usageSortDesc
		u.refreshAll()
	})
	detail := widget.NewButton("查看用户详情", func() {
		id := u.selectedUsageUser()
		if id == "" {
			dialog.ShowInformation("提示", "请先在总览中选中一位用户。", u.win)
			return
		}
		u.openUserDetail(id)
	})
	quota := widget.NewButton("编辑额度", func() {
		u.openQuotaDialog(u.selectedUsageUser())
	})
	top := container.NewBorder(nil, nil, head, container.NewHBox(sortBtn, detail, quota))
	return container.NewBorder(top, nil, nil, nil, u.usageTable)
}

func (u *UI) selectedUsageUser() string {
	// Fyne Table 的选中单元格通过 OnSelected 回调记录；这里用存储的行索引兜底。
	return u.selectedUserID
}

func (u *UI) showError(err error) {
	u.log("错误：" + err.Error())
	dialog.ShowError(err, u.win)
}

func (u *UI) reloadFromYAML() {
	dialog.ShowConfirm("确认重置",
		"将用 matchbox_cfg.yaml 覆盖系统平台与模型：\n1. YAML 中不存在的系统平台会被禁用；\n2. 用户自行填写的 API Key 会保留；\n3. 该操作不可撤销。",
		func(yes bool) {
			if !yes {
				return
			}
			if err := u.mgr.ReloadFromYAML(); err != nil {
				u.showError(err)
				return
			}
			u.log("已从配置文件重置")
			u.refreshAll()
		}, u.win)
}

func (u *UI) exportToYAML() {
	dialog.ShowConfirm("确认导出", "这将覆盖当前的 matchbox_cfg.yaml 与 matchbox_key.yaml 文件。", func(yes bool) {
		if !yes {
			return
		}
		if err := u.mgr.ExportToYAML(); err != nil {
			u.showError(err)
			return
		}
		u.log("已导出到配置文件（Key 仅以密文写入）")
	}, u.win)
}

// 兼容字符串工具：把用户输入的显示名裁剪为合法标识。
func slug(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, s))
}

func (u *UI) describeSelection() string {
	p, ok := u.selectedPlatformView()
	if !ok {
		return "未选择平台"
	}
	return fmt.Sprintf("%s (%s)", p.Name, p.BaseURL)
}
