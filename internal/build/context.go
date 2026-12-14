package build

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"lui-for-all/backend/internal/llm"
)

// projectDocCandidates 是 Python 原版 generate_project_context 扫描的 6 类自述文件。
var projectDocCandidates = []string{
	"README.md", "README.txt", "package.json", "requirements.txt", "pom.xml", "pyproject.toml",
}

// docHit 是一次文档扫描命中的单个文件及其前 3000 字原文。
type docHit struct {
	name    string
	content string
}

// truncateChars 按 rune 计数截取前 n 个字符。中文自述文件必须按「字」而不是
// 字节计量，否则 3000 字节只装得下约 1000 个汉字，会弱于原版 f.read(3000)。
func truncateChars(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n])
}

// scanProjectDocs 真正读取源码根目录下的 6 类自述文件。
// 返回 (命中文件及其原文, 未命中或读取失败的文件名)；缺失一律显式登记，
// 绝不静默跳过。
func scanProjectDocs(sourcePath string) ([]docHit, []string) {
	hits := []docHit{}
	missing := make([]string, 0, len(projectDocCandidates))
	if sourcePath == "" {
		missing = append(missing, projectDocCandidates...)
		return hits, missing
	}
	info, err := os.Stat(sourcePath)
	if err != nil || !info.IsDir() {
		// 路径不存在或不是目录：6 类候选全部记为未命中，供 verify-source-path 诊断。
		missing = append(missing, projectDocCandidates...)
		return hits, missing
	}
	for _, name := range projectDocCandidates {
		data, readErr := os.ReadFile(filepath.Join(sourcePath, name))
		if readErr != nil {
			missing = append(missing, name)
			continue
		}
		hits = append(hits, docHit{name: name, content: truncateChars(string(data), 3000)})
	}
	return hits, missing
}

// ScanProjectDocs 扫描源码根目录下的 6 类自述文件，返回
// (命中的文件名清单, 未命中或读取失败的文件名清单)。
// 主代理可据此做 verify-source-path 诊断：命中为空即说明路径下没有任何
// 常见自述文件，缺失清单则明确指出哪些候选被跳过。
func ScanProjectDocs(sourcePath string) ([]string, []string) {
	hits, missing := scanProjectDocs(sourcePath)
	found := make([]string, 0, len(hits))
	for _, h := range hits {
		found = append(found, h.name)
	}
	return found, missing
}

// scanNote 把命中与缺失清单写成返回文本里可见的扫描报告，杜绝静默。
func scanNote(hits []docHit, missing []string) string {
	foundNames := make([]string, 0, len(hits))
	for _, h := range hits {
		foundNames = append(foundNames, h.name)
	}
	foundText, missingText := "（无）", "（无）"
	if len(foundNames) > 0 {
		foundText = strings.Join(foundNames, "、")
	}
	if len(missing) > 0 {
		missingText = strings.Join(missing, "、")
	}
	return fmt.Sprintf("【项目文档扫描清单】命中：%s；未命中：%s", foundText, missingText)
}

// composeDocs 把命中的文档原文拼成上限 3000 字的上下文。
// 原版只取第一个命中文件；这里汇总全部命中文件，信息量不低于原版。
func composeDocs(hits []docHit) string {
	var b strings.Builder
	for _, h := range hits {
		b.WriteString("来源文件: " + h.name + "\n内容截取:\n" + h.content + "\n---\n")
	}
	return truncateChars(b.String(), 3000)
}

// GenerateProjectContextFromSource 扫描 6 类自述文件、拼成上限 3000 字的上下文，
// 调用 LLM 生成项目概述并把扫描清单写进返回值。
// LLM 不可用或无命中时返回「由文档原文直接组成的确定性摘要 + 明确 error」，
// 绝不静默返回空串。
func GenerateProjectContextFromSource(ctx context.Context, client *llm.Client, resolve ModelResolver, sourcePath string) (string, error) {
	hits, missing := scanProjectDocs(sourcePath)
	note := scanNote(hits, missing)
	docsText := composeDocs(hits)
	deterministic := note + "\n【文档原文组成的确定性摘要】\n" + docsText

	if len(hits) == 0 {
		return deterministic, fmt.Errorf(
			"源码路径 %q 下未扫描到任何项目自述文件（已检查: %s），已返回文档原文组成的确定性摘要",
			sourcePath, strings.Join(projectDocCandidates, ", "))
	}
	if err := ctx.Err(); err != nil {
		return deterministic, fmt.Errorf("上下文已取消: %w（已返回文档原文组成的确定性摘要）", err)
	}
	if client == nil || resolve == nil {
		return deterministic, fmt.Errorf("LLM 客户端或模型解析器不可用，已返回文档原文组成的确定性摘要")
	}
	base, err := resolve(ctx, llm.DirectorUsageKey)
	if err != nil {
		return deterministic, fmt.Errorf("解析模型配置失败: %w（已返回文档原文组成的确定性摘要）", err)
	}
	base.Messages = []llm.Message{
		{Role: "system", Content: llm.ProjectContextPrompt},
		{Role: "user", Content: note + "\n\n" + docsText},
	}
	base.UserID, base.AgentName = "-1", "project_context"
	res, err := client.Chat(ctx, base)
	if err != nil {
		return deterministic, fmt.Errorf("LLM 生成项目概述失败: %w（已返回文档原文组成的确定性摘要）", err)
	}
	content := strings.TrimSpace(res.Content)
	if content == "" {
		return deterministic, fmt.Errorf("LLM 返回空概述，已返回文档原文组成的确定性摘要")
	}
	// 返回值显式带上扫描清单，让调用方能核对到底扫描了哪些文件。
	return "【AI 提取的全局业务上下文】：" + content + "\n" + note, nil
}

// generateProjectContextFromDocs 是文档片段形态的实现：把已抽取的文档文本
// 交给 LLM 概括。LLM 不可用时同样返回确定性摘要 + 明确 error。
func generateProjectContextFromDocs(ctx context.Context, client *llm.Client, resolve ModelResolver, docs []string) (string, error) {
	var b strings.Builder
	count := 0
	for _, doc := range docs {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		b.WriteString(truncateChars(doc, 3000))
		b.WriteString("\n---\n")
		count++
		if len([]rune(b.String())) >= 12000 {
			break
		}
	}
	if count == 0 {
		return "", nil
	}
	deterministic := "【文档原文组成的确定性摘要】\n" + truncateChars(b.String(), 3000)
	if client == nil || resolve == nil {
		return deterministic, fmt.Errorf("LLM 客户端或模型解析器不可用，已返回文档原文组成的确定性摘要")
	}
	base, err := resolve(ctx, llm.DirectorUsageKey)
	if err != nil {
		return deterministic, fmt.Errorf("解析模型配置失败: %w（已返回文档原文组成的确定性摘要）", err)
	}
	base.Messages = []llm.Message{
		{Role: "system", Content: llm.ProjectContextPrompt},
		{Role: "user", Content: b.String()},
	}
	base.UserID, base.AgentName = "-1", "project_context"
	res, err := client.Chat(ctx, base)
	if err != nil {
		return deterministic, fmt.Errorf("LLM 生成项目概述失败: %w（已返回文档原文组成的确定性摘要）", err)
	}
	content := strings.TrimSpace(res.Content)
	if content == "" {
		return deterministic, fmt.Errorf("LLM 返回空概述，已返回文档原文组成的确定性摘要")
	}
	return "【AI 提取的全局业务上下文】：" + content, nil
}

// GenerateProjectContext 是项目上下文的统一入口，兼容两种输入形态：
//   - source 为 string：视为源码根目录，扫描 6 类自述文件后总结（推荐，
//     与 Python 原版 generate_project_context 的 source_path 语义一致）；
//   - source 为 []string 或 nil：视为已抽取的文档片段（历史调用形态）。
//
// Go 不支持同名重载，因此用单一入口按入参类型派发；强类型的扫描入口见
// GenerateProjectContextFromSource。
func GenerateProjectContext(ctx context.Context, client *llm.Client, resolve ModelResolver, source any) (string, error) {
	switch v := source.(type) {
	case string:
		return GenerateProjectContextFromSource(ctx, client, resolve, v)
	case []string:
		return generateProjectContextFromDocs(ctx, client, resolve, v)
	case nil:
		return generateProjectContextFromDocs(ctx, client, resolve, nil)
	default:
		return "", fmt.Errorf("不支持的项目上下文输入类型 %T，需要 string 源码路径或 []string 文档片段", source)
	}
}
