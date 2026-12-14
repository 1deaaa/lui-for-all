//go:build gui

package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/matchbox"
)

func (u *UI) buildModelTab() fyne.CanvasObject {
	hint := widget.NewLabel("维护当前平台的已配置模型。选中后可用上移/下移调整顺序，排序后的第一项更适合作为默认选择。")
	hint.Wrapping = fyne.TextWrapWord
	buttons := container.NewGridWithColumns(3,
		widget.NewButton("新增模型", func() { u.openModelDialog("", nil) }),
		widget.NewButton("编辑模型", func() {
			m, ok := u.selectedModelView()
			if !ok {
				return
			}
			u.openModelDialog("", &m)
		}),
		widget.NewButton("删除模型", u.deleteModel),
		widget.NewButton("上移", func() { u.moveModel(-1) }),
		widget.NewButton("下移", func() { u.moveModel(1) }),
		widget.NewButton("测试模型", u.testModel),
		widget.NewButton("测试 Embedding", u.testEmbedding),
		widget.NewButton("流式测速", u.speedTest),
		widget.NewButton("探测并同步", u.probeAndSync),
	)
	return container.NewBorder(container.NewVBox(hint, widget.NewSeparator()), buttons, nil, nil, u.modelList)
}

func (u *UI) buildProbeTab() fyne.CanvasObject {
	hint := widget.NewLabel("探测兼容 OpenAI 协议的平台模型列表，并将结果一键加入当前平台。")
	hint.Wrapping = fyne.TextWrapWord
	filterRow := container.NewBorder(nil, nil, widget.NewLabel("筛选"),
		widget.NewButton("清除", func() { u.filterEntry.SetText("") }), u.filterEntry)
	buttons := container.NewGridWithColumns(3,
		widget.NewButton("开始探测", func() { u.probeModels(false) }),
		widget.NewButton("添加选中模型", func() { u.openModelDialog(u.selectedProbe, nil) }),
		widget.NewButton("按自定义名称添加", func() { u.openModelDialog(u.filter, nil) }),
	)
	return container.NewBorder(container.NewVBox(hint, widget.NewSeparator(), filterRow), buttons, nil, nil, u.probeList)
}

func (u *UI) probeCacheKey(p matchbox.PlatformView) string {
	key, _ := u.mgr.DecryptedPlatformKey(p.ID)
	return p.Name + "::" + p.BaseURL + "::" + key
}

func (u *UI) invalidateProbeCache() {
	p, ok := u.selectedPlatformView()
	if ok {
		delete(u.probeCache, u.probeCacheKey(p))
	}
}

// probeModels 复刻 model_panel.probe_models：命中缓存直接渲染，否则后台请求 /models。
func (u *UI) probeModels(autoStart bool) {
	p, ok := u.selectedPlatformView()
	if !ok {
		return
	}
	cacheKey := u.probeCacheKey(p)
	if cached, ok := u.probeCache[cacheKey]; ok {
		u.probed = cached
		u.refreshProbeList()
		return
	}
	if autoStart {
		u.log("切换平台，自动探测一次 " + p.Name)
	}
	key, _ := u.mgr.DecryptedPlatformKey(p.ID)
	u.runAsync("探测 "+p.Name+" 模型列表", func() (string, error) {
		models, err := llm.ProbeModels(context.Background(), u.http, p.BaseURL, key, 8*time.Second)
		if err != nil {
			return "", err
		}
		fyne.Do(func() {
			u.probeCache[cacheKey] = models
			u.probed = models
			u.refreshProbeList()
		})
		return fmt.Sprintf("发现 %d 个模型", len(models)), nil
	})
}

func (u *UI) probeAndSync() {
	p, ok := u.selectedPlatformView()
	if !ok {
		return
	}
	models := u.filteredProbed()
	if len(models) == 0 {
		dialog.ShowInformation("提示", "请先执行探测，或输入筛选条件后按自定义名称添加。", u.win)
		return
	}
	seeds := make([]matchbox.ModelSeed, 0, len(models))
	for _, m := range models {
		mod := matchbox.Model{
			ModelName: m.ID, DisplayName: m.ID, IsEmbedding: m.IsEmbedding,
			MaxContextTokens: m.MaxContextTokens, MaxOutputTokens: m.MaxOutputTokens, ExtraBody: "{}",
		}
		if m.IsEmbedding {
			mod.OutputModalities = []string{string(matchbox.ModalityEmbedding)}
		}
		seeds = append(seeds, matchbox.ModelSeed{DisplayName: m.ID, Model: mod})
	}
	created, err := u.mgr.SyncModels(p.ID, seeds)
	if err != nil {
		u.showError(err)
		return
	}
	u.log(fmt.Sprintf("探测同步完成：%d 个模型", len(created)))
	u.refreshAll()
}

func (u *UI) deleteModel() {
	m, ok := u.selectedModelView()
	if !ok {
		return
	}
	dialog.ShowConfirm("确认删除", "确定禁用模型「"+m.EffectiveDisplayName()+"」吗？", func(yes bool) {
		if !yes {
			return
		}
		if err := u.mgr.DisableModel(m.ID); err != nil {
			u.showError(err)
			return
		}
		u.log("已禁用模型：" + m.EffectiveDisplayName())
		u.refreshAll()
	}, u.win)
}

// moveModel 用上移/下移按钮实现原版拖拽排序的等价能力。
func (u *UI) moveModel(delta int) {
	ids := make([]int64, 0, len(u.models))
	pos := -1
	for i, m := range u.models {
		ids = append(ids, m.ID)
		if m.ID == u.selectedModel {
			pos = i
		}
	}
	if pos < 0 || pos+delta < 0 || pos+delta >= len(ids) {
		return
	}
	ids[pos], ids[pos+delta] = ids[pos+delta], ids[pos]
	if err := u.mgr.ReorderModels(u.currentPlatform, ids); err != nil {
		u.showError(err)
		return
	}
	u.log(fmt.Sprintf("模型排序已更新（%d → %d）", pos, pos+delta))
	u.refreshAll()
}

// openModelDialog 复刻添加/编辑模型对话框的全部字段与校验。
func (u *UI) openModelDialog(defaultID string, edit *matchbox.Model) {
	display := widget.NewEntry()
	if defaultID != "" {
		display.SetText(defaultID)
	}
	modelID := widget.NewEntry()
	modelID.SetPlaceHolder("上游真实模型 ID")
	embedding := widget.NewCheck("Embedding 模型", nil)
	tempEnabled := widget.NewCheck("启用 Temperature（默认关闭）", nil)
	temp := widget.NewEntry()
	temp.SetText("0.7")
	temp.Disable()
	tempEnabled.OnChanged = func(on bool) {
		if on {
			temp.Enable()
			dialog.ShowInformation("Temperature 参数警告",
				"部分推理模型不支持 temperature；启用后若上游报错请关闭本选项。", u.win)
		} else {
			temp.Disable()
		}
	}
	maxCtx := widget.NewEntry()
	maxCtx.SetText(strconv.Itoa(matchbox.DefaultMaxContextTokens))
	maxOut := widget.NewEntry()
	maxOut.SetText(strconv.Itoa(matchbox.DefaultMaxOutputTokens))
	inPrice := widget.NewEntry()
	inPrice.SetText("0")
	outPrice := widget.NewEntry()
	outPrice.SetText("0")
	extra := widget.NewMultiLineEntry()
	extra.SetPlaceHolder(`{"reasoning_effort": "high"}  # 支持注释与 Python 字面量`)
	extra.SetMinRowsVisible(4)

	title := "添加模型"
	if edit != nil {
		title = "编辑模型"
		display.SetText(edit.EffectiveDisplayName())
		modelID.SetText(edit.ModelName)
		modelID.Disable()
		embedding.SetChecked(edit.IsEmbeddingModel())
		if edit.Temperature != nil {
			tempEnabled.SetChecked(true)
			temp.SetText(fmt.Sprintf("%g", *edit.Temperature))
		}
		maxCtx.SetText(strconv.Itoa(edit.MaxContextTokens))
		maxOut.SetText(strconv.Itoa(edit.MaxOutputTokens))
		inPrice.SetText(fmt.Sprintf("%g", edit.InputPricePerMillion))
		outPrice.SetText(fmt.Sprintf("%g", edit.OutputPricePerMillion))
		extra.SetText(edit.ExtraBody)
	}
	// 探测结果自动填入 token 上限（复刻 dialogs.py）
	if edit == nil && defaultID != "" {
		for _, m := range u.probed {
			if m.ID == defaultID {
				if m.MaxContextTokens > 0 {
					maxCtx.SetText(strconv.Itoa(m.MaxContextTokens))
				}
				if m.MaxOutputTokens > 0 {
					maxOut.SetText(strconv.Itoa(m.MaxOutputTokens))
				}
				break
			}
		}
	}
	form := widget.NewForm(
		widget.NewFormItem("显示名称", display),
		widget.NewFormItem("模型 ID", modelID),
		widget.NewFormItem("", embedding),
		widget.NewFormItem("", tempEnabled),
		widget.NewFormItem("Temperature（0.3 - 1.5）", temp),
		widget.NewFormItem("最大上下文", maxCtx),
		widget.NewFormItem("最大单次输出", maxOut),
		widget.NewFormItem("输入价格（每 1M token，0 表示免费）", inPrice),
		widget.NewFormItem("输出价格（每 1M token，0 表示免费）", outPrice),
		widget.NewFormItem("Extra Body (JSON)", extra),
	)
	save := widget.NewButton("保存", func() {
		name := modelID.Text
		if name == "" {
			name = display.Text
		}
		cleanExtra, err := matchbox.ParseExtraBody(extra.Text)
		if err != nil {
			u.showError(err)
			return
		}
		var temperature *float64
		if tempEnabled.Checked {
			v, err := strconv.ParseFloat(strings.TrimSpace(temp.Text), 64)
			if err != nil || v < 0.3 || v > 1.5 {
				u.showError(fmt.Errorf("Temperature 必须在 0.3~1.5 之间"))
				return
			}
			temperature = new(v) // Go 1.26 new(expr)
		}
		mod := matchbox.Model{
			DisplayName: display.Text, ModelName: name, ExtraBody: cleanExtra,
			Temperature: temperature, IsEmbedding: embedding.Checked,
			MaxContextTokens:      parseIntOr(maxCtx.Text, matchbox.DefaultMaxContextTokens),
			MaxOutputTokens:       parseIntOr(maxOut.Text, matchbox.DefaultMaxOutputTokens),
			InputPricePerMillion:  parseFloatOr(inPrice.Text, 0),
			OutputPricePerMillion: parseFloatOr(outPrice.Text, 0),
			InputModalities:       []string{string(matchbox.ModalityText)},
			OutputModalities:      []string{string(matchbox.ModalityText)},
		}
		if embedding.Checked {
			mod.OutputModalities = []string{string(matchbox.ModalityEmbedding)}
		}
		if edit != nil {
			if _, err := u.mgr.UpdateModel(edit.ID, mod); err != nil {
				u.showError(err)
				return
			}
			u.log("已更新模型：" + name)
		} else {
			if _, err := u.mgr.AddModel(u.currentPlatform, mod, true); err != nil {
				u.showError(err)
				return
			}
			u.log("已添加模型：" + name)
		}
		u.dlg.Hide()
		u.refreshAll()
	})
	cancel := widget.NewButton("取消", func() { u.dlg.Hide() })
	content := container.NewBorder(nil, container.NewGridWithColumns(2, cancel, save), nil, nil,
		container.NewVScroll(form))
	u.dlg = dialog.NewCustom(title, "关闭", content, u.win)
	u.dlg.Resize(fyne.NewSize(720, 640))
	u.dlg.Show()
}

func parseIntOr(s string, fallback int) int {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func parseFloatOr(s string, fallback float64) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return fallback
	}
	return v
}

func (u *UI) platformCredentials() (baseURL, key string, ok bool) {
	p, found := u.selectedPlatformView()
	if !found {
		return "", "", false
	}
	key, _ = u.mgr.DecryptedPlatformKey(p.ID)
	return p.BaseURL, key, true
}

func (u *UI) testModel() {
	m, ok := u.selectedModelView()
	if !ok {
		return
	}
	base, key, found := u.platformCredentials()
	if !found {
		return
	}
	u.runAsync("测试模型 "+m.ModelName, func() (string, error) {
		res, err := llm.TestChat(context.Background(), u.http, base, key, m.ModelName)
		if err != nil {
			return res.RawJSON, err
		}
		fyne.Do(func() {
			dialog.ShowInformation("测试成功", "响应预览：\n"+truncateText(res.RawJSON, 800), u.win)
		})
		return fmt.Sprintf("耗时 %dms / 输出 %d token", res.ElapsedMS, res.Usage.CompletionTokens), nil
	})
}

func (u *UI) testEmbedding() {
	m, ok := u.selectedModelView()
	if !ok {
		return
	}
	base, key, found := u.platformCredentials()
	if !found {
		return
	}
	u.runAsync("测试 Embedding "+m.ModelName, func() (string, error) {
		res, err := llm.TestEmbedding(context.Background(), u.http, base, key, m.ModelName)
		if err != nil {
			return res.Detail, err
		}
		return fmt.Sprintf("向量维度 %d", res.Dimension), nil
	})
}

func (u *UI) speedTest() {
	m, ok := u.selectedModelView()
	if !ok {
		return
	}
	base, key, found := u.platformCredentials()
	if !found {
		return
	}
	u.runAsync("流式测速 "+m.ModelName, func() (string, error) {
		final, err := llm.SpeedTest(context.Background(), u.http, base, key, m.ModelName, func(sample llm.SpeedSample) {
			u.log(fmt.Sprintf("测速 %s：%.1f tok/s，累计 %d token，首字 %dms",
				sample.Phase, sample.TokensPerSecond, sample.TotalTokens, sample.FirstTokenMS))
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("平均 %.2f token/s，总 %d token，首字延迟 %dms",
			final.TokensPerSecond, final.TotalTokens, final.FirstTokenMS), nil
	})
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…（已截断）"
}
