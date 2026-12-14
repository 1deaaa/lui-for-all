<template>
  <div
    class="markdown-renderer"
    :class="{ 'streaming-mode': streaming }"
    ref="rootEl"
  >
    <!-- 公式保护后渲染：闭合公式以占位符进入流式切分，渲染完成后还原为 KaTeX -->
    <div v-if="useProtectedRender" class="rendered-content" v-html="protectedHtml" />
    <VueMarkdown
      v-else
      ref="markdownRenderer"
      :content="content"
      :md="markdown"
      :plugin="plugins"
      :fence-plugin="fencePlugins"
      class="rendered-content"
    />
  </div>
</template>

<script>
import { ref, computed, onMounted, watch, nextTick } from 'vue'
import { useI18n } from 'vue-i18n'
import VueMarkdown from 'vue-markdown-stream'
import 'vue-markdown-stream/dist/index.css'
import MarkdownIt from 'markdown-it'
import { full as emoji } from 'markdown-it-emoji'
import markdownItTexmath from 'markdown-it-texmath'
import katex from 'katex'
import 'katex/dist/katex.min.css'
// 如果有 MermaidChart.vue 文件，可以导入它
import MermaidChart from './MermaidChart.vue'
// 导入 Echarts 组件
import Echarts from './Echarts.vue'

export default {
  name: 'MarkdownRenderer',
  components: {
    VueMarkdown
  },
  props: {
    content: {
      type: String,
      required: true
    },
    streaming: {
      type: Boolean,
      default: false
    }
  },
  setup(props) {
    const { t, locale } = useI18n()
    const markdownRenderer = ref(null)
    const rootEl = ref(null)

    // 显式关闭原始 HTML，避免 LLM 输出被当作浏览器标记执行。
    const markdown = new MarkdownIt({
      html: false,
      linkify: true,
      breaks: true,
    })
    // 公式保护渲染的正文用「不挂 texmath」的实例：真实公式已抽成占位符，剩下的 $$/$ 只是正文提及
    // （如「用 $$ 定界」、「独立公式的代码跨段提及」），若再挂 texmath 会被插件误配对，吞掉真正的块级公式。
    // 单条公式的 KaTeX 输出由 renderMathHtml 直调 katex 生成，不经 markdown-it 转义层。
    const markdownNoMath = new MarkdownIt({
      html: false,
      linkify: true,
      breaks: true,
    })
    markdownNoMath.use(emoji)
    
    // 启用 emoji 与 LaTeX(KaTeX) 渲染（行内与块级）
    // markdown-it-katex 默认支持 $...$ 与 $$...$$ 语法
    const plugins = [
      [emoji],
      [markdownItTexmath, {
        engine: 'katex',
        delimiters: 'dollars',
        katexOptions: {
          throwOnError: false,
          strict: false,
          output: 'htmlAndMathml'
        }
      }]
    ]

    // 公式保护：vue-markdown-stream 按字符增量切分，未闭合的公式会在半截状态
    // 被当普通文本固化（表现为 frac/text 散成逐字、块级公式整段消失）。
    // 这里在文本进入渲染器前，把已闭合的公式抽成不可切分的占位符，渲染后
    // 再把占位符替换回 KaTeX 输出；未闭合的尾巴原样保留（闭合后下一帧再抽取）。
    const MATH_PLACEHOLDER_PREFIX = '\uE000MATH'
    const MATH_PLACEHOLDER_SUFFIX = '\uE001'

    // 判断一段候选 $$...$$ 内容是否是真正的块级公式：
    // 真公式含 LaTeX 命令（\frac/\text/\sqrt…）或数学结构符号（^ _ { } = < > / 上标下标）；
    // 正文对定界符的提及（如「用 $$ 定界）：」与真公式起点误配出的候选）不含这些信号，
    // 且以中文句读收尾。两者任一不满足都判为提及而非公式，避免朴素配对吞掉正文。
    function isRealDisplayMath(content) {
      const c = content.trim()
      if (!c) return false
      if (c.includes('$$')) return false
      const hasTexCommand = /\\[a-zA-Z]+/.test(c)
      const hasMathStruct = /[\^_{}=<>+\-*/]/.test(c)
      if (!hasTexCommand && !hasMathStruct) return false
      // 提及型候选以中文标点/冒号收尾（如「定界）：\n\n」），公式内容不以此收尾
      if (/[：:，。；、）》]$/.test(c) && !hasTexCommand) return false
      if (/[：:，。；、）》]$/.test(c) && c.length < 12) return false
      return true
    }

    // 判断一段候选 $...$ 内容是否是真正的行内公式（排除正文里的货币/价格/提及 $$ 的半边）：
    // 须含公式信号或结构符号；纯中文短语（如「定界」）不算。
    function isRealInlineMath(content) {
      const c = content.trim()
      if (!c) return false
      if (c.includes('$')) return false
      const hasTexCommand = /\\[a-zA-Z]+/.test(c)
      const hasMathStruct = /[\^_{}=<>]/.test(c)
      if (hasTexCommand || hasMathStruct) return true
      // 无信号时仅当整串像单个变量/简单表达式（如 x、E）才算；含中文散句的不算
      if (/[一-鿿]/.test(c)) return false
      if (/^[A-Za-z0-9\s+\-*/().]+$/.test(c) && /[A-Za-z]/.test(c)) return true
      return false
    }

    // 逐字扫描并抽取 $/$$ 公式。两遍处理：先块级 $$（跨行），再行内 $（同行）。
    // 对每对候选先过 isReal*Math 信号校验，不过的当正文提及跳过、继续向后配对，
    // 这样「用 $$ 定界）：\n\n$$ 真公式 $$」里提及的 $$ 不会和真公式起点误配。
    function scanStashDollarMath(text, stash) {
      let out = ''
      let i = 0
      const n = text.length
      while (i < n) {
        // 块级 $$…$$
        if (text.startsWith('$$', i)) {
          const close = text.indexOf('$$', i + 2)
          if (close !== -1) {
            const content = text.slice(i + 2, close)
            if (isRealDisplayMath(content)) {
              out += stash(text.slice(i, close + 2))
              i = close + 2
              continue
            }
            // 提及型：跳过这一个 $$，把它当普通文本输出后继续向后找真公式起点
            out += '$$'
            i += 2
            continue
          }
          // 未闭合的 $$（流式半截）：整段尾巴原样保留，待闭合后再抽取
          out += text.slice(i)
          break
        }
        // 行内 $…$（同行，不跨 $$）
        if (text[i] === '$') {
          const close = text.indexOf('$', i + 1)
          const newline = text.indexOf('\n', i + 1)
          if (close !== -1 && (newline === -1 || close < newline)) {
            const content = text.slice(i + 1, close)
            // 排除把 $$ 的一半当行内起点：紧跟的 $ 已在块级分支处理，这里只处理单 $
            if (!text.startsWith('$$', i) && isRealInlineMath(content)) {
              out += stash(text.slice(i, close + 1))
              i = close + 1
              continue
            }
          }
          out += text[i]
          i += 1
          continue
        }
        out += text[i]
        i += 1
      }
      return out
    }

    function protectMath(text) {
      const math = []
      const stash = (raw) => {
        const idx = math.length
        math.push(raw)
        return `${MATH_PLACEHOLDER_PREFIX}${idx}${MATH_PLACEHOLDER_SUFFIX}`
      }
      let out = text
      // 先解包围栏里被误包起来的公式（模型偶尔把 $$...$$ 包进 ``` 代码块中，
      // markdown-it 会当代码吞掉，表现为块级公式整段以纯文本出现）。
      // 注意：只解包「整块即一条公式」的围栏，普通代码块不碰。
      out = out.replace(/```[a-zA-Z0-9_-]*\s*\n\s*(\$\$[\s\S]*?\$\$)\s*\n?```/g, '$1')
      // 再逐字扫描抽公式。不能用朴素正则 /\$\$[\s\S]*?\$\$/g：正文常提及定界符本身
      // （如「独立成行公式示例（用 $$ 定界）：」里的 $$），朴素正则会把该 $$ 和后面
      // 真块级公式的起始 $$ 误配成一对，把中间正文+真公式起点一起吞掉，表现为
      // 真公式变纯文本、提及处被当 display 公式染红、后续说明段颜色错乱。
      // 扫描规则（与 markdown-it-texmath 的 dollars 行为对齐，另加保护）：
      //   - $$...$$：块级。起始 $$ 若含「空内容}($)」或紧跟的大意由后面决定——我们要求内容
      //     双向非纯定界提及：内容两端 trim 后非空且不以 $ 开头/结尾；且不能把「用 $$ 定界」这种
      //     单侧提及与后文闭合误配。策略：先找齐所有 $$ 位置，再按「$$ 成对、内容含 LaTeX 命令或
      //     数学符号、且起始 $$ 前非中文动词提及型」过滤——更稳妥的是按段落/行首锚定：
      //     块级公式通常独占一段（前后为空行）或以 $$ 开头。行内提及的 $$ 不在行首/行尾，
      //     且其后紧跟中文标点/文字（定界）：）——内容含 CJK 标点收尾的判为提及不当公式。
      // 实现：逐字扫描，遇到 $$ 时向后找下一个 $$；候选内容须满足：
      //   1) trim 非空；2) 不含「$$」串扰（已由最近配对保证）；
      //   3) 含至少一种公式信号：\命令、^、_、{、}、=、<、>、希腊/数学符号区，或单字母变量式；
      //   4) 候选内容首尾不含 CJK 句读标点（：、。，；、））且不以纯中文短语结尾的「提及型」——
      //      提及型如「 定界）：\n\n」或「...$$\n单独…」里跨段的候选会被信号规则挡下（无 \ 与数学符）。
      // 若候选不满足 3/4，则该 $$ 视为正文提及，跳过它继续向后找下一对。
      out = scanStashDollarMath(out, stash)
      // 兼容 \(...\) 与 \[...\] 定界（模型偶尔输出这两种形式）
      out = out.replace(/\\\([\s\S]*?\\\)/g, (m) => stash(m))
      out = out.replace(/\\\[[\s\S]*?\\\]/g, (m) => stash(m))
      return { text: out, math }
    }
    function restoreMath(html, math) {
      if (!math.length) return html
      let out = html
      math.forEach((raw, idx) => {
        const placeholder = `${MATH_PLACEHOLDER_PREFIX}${idx}${MATH_PLACEHOLDER_SUFFIX}`
        // 占位符可能被 markdown-it 转义/拆到不同节点：同时兼容裸占位符与转义实体形态
        out = out.split(placeholder).join(renderMathHtml(raw))
        const escaped = placeholder.replace(/\uE000/g, '&#xe000;').replace(/\uE001/g, '&#xe001;')
        if (escaped !== placeholder) out = out.split(escaped).join(renderMathHtml(raw))
      })
      return out
    }
    function renderMathHtml(raw) {
      // 直接渲染单条公式：剥定界符后交给 KaTeX，完全绕开 markdown-it 的文本转义层——
      // 此前经 markdown.render 时，公式里的反斜杠命令（\frac/\text 的 \）会被
      // 当普通文本转义/切分，导致 KaTeX 收到的是被拆散的 \t+ext 而整条报红散字。
      const isDisplay = /^\$\$[\s\S]*\$\$$/.test(raw.trim())
        || /^\\\[[\s\S]*\\\]$/.test(raw.trim())
      let tex = raw.trim()
      if (tex.startsWith('$$')) tex = tex.slice(2)
      else if (tex.startsWith('\\(')) tex = tex.slice(2)
      else if (tex.startsWith('\\[')) tex = tex.slice(2)
      else if (tex.startsWith('$')) tex = tex.slice(1)
      if (tex.endsWith('$$')) tex = tex.slice(0, -2)
      else if (tex.endsWith('\\)')) tex = tex.slice(0, -2)
      else if (tex.endsWith('\\]')) tex = tex.slice(0, -2)
      else if (tex.endsWith('$')) tex = tex.slice(0, -1)
      tex = tex.trim()
      try {
        const html = katex.renderToString(tex, {
          displayMode: isDisplay,
          throwOnError: false,
          strict: false,
          output: 'htmlAndMathml',
        })
        return isDisplay
          ? `<span class="katex-display">${html}</span>`
          : html
      } catch {
        return raw
      }
    }
    
    // 定义 fence 插件
    const fencePlugins = {
      // 添加 Mermaid 支持（兼容两种 fence 名称）
      mermaid: MermaidChart,
      mermaidChart: MermaidChart,
      // 添加 Echarts 支持
      echarts: Echarts
    }
    
    // 如果需要在组件挂载后执行某些操作
    const enhanceCodeBlocks = () => {
      nextTick(() => {
        const container = rootEl.value
        if (!container) return

        const codeBlocks = container.querySelectorAll('pre')
        codeBlocks.forEach((pre) => {
          if (pre.dataset.enhanced === 'true') return
          const codeElement = pre.querySelector('code')

          const wrapper = document.createElement('div')
          wrapper.className = 'code-block-container'

          const header = document.createElement('div')
          header.className = 'code-block-header'

          const languageLabel = document.createElement('span')
          languageLabel.className = 'code-block-language'
          const languageMatch = codeElement?.className?.match(/language-([\w+-]+)/i)
          languageLabel.textContent = languageMatch ? languageMatch[1].toUpperCase() : t('markdown.codeLanguageDefault')

          const copyButton = document.createElement('button')
          copyButton.type = 'button'
          copyButton.className = 'code-block-copy-button'
          copyButton.textContent = t('markdown.copyCode')

          const resetButtonState = (text = t('markdown.copyCode')) => {
            copyButton.textContent = text
            copyButton.classList.remove('copied', 'error')
          }

          copyButton.addEventListener('click', async () => {
            const codeText = codeElement?.innerText ?? ''
            if (!codeText) return

            try {
              await navigator.clipboard.writeText(codeText)
              copyButton.textContent = t('markdown.copied')
              copyButton.classList.add('copied')
            } catch (error) {
              copyButton.textContent = t('markdown.copyFailed')
              copyButton.classList.add('error')
              console.error('复制代码失败:', error)
            }

            setTimeout(() => resetButtonState(), 2000)
          })

          header.appendChild(languageLabel)
          header.appendChild(copyButton)

          pre.dataset.enhanced = 'true'
          pre.classList.add('code-block')

          pre.parentNode?.insertBefore(wrapper, pre)
          wrapper.appendChild(header)
          wrapper.appendChild(pre)
        })

        const links = container.querySelectorAll('a[href]')
        links.forEach((anchor) => {
          if (anchor.dataset.enhanced === 'true') return

          // 检查链接是否包含图片标签,如果是图片链接则跳过处理
          const hasImage = anchor.querySelector('img')
          if (hasImage) {
            // 图片链接不做处理,让图片正常显示
            anchor.dataset.enhanced = 'true'
            return
          }

          anchor.setAttribute('target', '_blank')
          anchor.setAttribute('rel', 'noopener noreferrer')

          const handleClick = (event) => {
            const href = anchor.getAttribute('href')
            if (!href) return
            event.preventDefault()
            window.open(href, '_blank', 'noopener')
          }

          anchor.addEventListener('click', handleClick)
          anchor.dataset.enhanced = 'true'
        })
      })
    }

    onMounted(() => {
      enhanceCodeBlocks()
    })

    watch(
      () => props.content,
      () => {
        enhanceCodeBlocks()
      }
    )

    watch(
      () => locale.value,
      () => {
        enhanceCodeBlocks()
      },
    )

    // 保护渲染：只要文本里出现公式定界符（包括流式半截未闭合）就走保护路径整段渲染，
    // 把闭合公式抽成占位符、未闭合公式尾巴整段保留，避免 vue-markdown-stream 增量
    // 切分把 \frac/\text 拆散或把块级公式吞进代码块。无任何定界符时保持原流式路径不变。
    const protectedState = computed(() => protectMath(props.content || ''))
    const useProtectedRender = computed(() =>
      protectedState.value.math.length > 0 || /\$|\\\(|\\\[/.test(props.content || ''))
    const protectedHtml = computed(() => {
      if (!useProtectedRender.value) return ''
      const rendered = markdownNoMath.render(protectedState.value.text)
      return restoreMath(rendered, protectedState.value.math)
    })
    watch(protectedHtml, () => {
      enhanceCodeBlocks()
    })

    return {
      markdownRenderer,
      rootEl,
      markdown,
      plugins,
      fencePlugins,
      useProtectedRender,
      protectedHtml
    }
  }
}
</script>

<style>
/* 保留原有的样式 */
.markdown-renderer {
  word-break: normal;
  overflow-wrap: break-word;
  hyphens: none;
  line-height: 1.6;
  text-align: left;
  overflow-x: auto; /* 横向可滚动，容纳宽图表 */
  color: #1a202c; /* 默认深色文字 */
}

.rendered-content {
  min-width: auto;
  width: 100%;
  display: block;
  word-break: normal;
  overflow-wrap: break-word;
  hyphens: none;
  color: #1a202c; /* 深色文字 */
}

/* 让图表块可以根据内容自适应宽度，同时不超出容器（横向滚动） */
.echarts-block,
.mermaid-block {
  display: inline-block;
  max-width: 100%;
}

/* 标题样式 */
.markdown-renderer h1,
.markdown-renderer h2,
.markdown-renderer h3,
.markdown-renderer h4,
.markdown-renderer h5,
.markdown-renderer h6 {
  margin-top: 1.5em;
  margin-bottom: 0.5em;
  font-weight: 600;
  line-height: 1.25;
  text-align: left;
  color: #1a202c; /* 深色文字 */
}

.markdown-renderer h1 { font-size: 2em; border-bottom: 1px solid #eee; padding-bottom: 0.3em; }
.markdown-renderer h2 { font-size: 1.5em; border-bottom: 1px solid #eee; padding-bottom: 0.3em; }
.markdown-renderer h3 { font-size: 1.3em; }
.markdown-renderer h4 { font-size: 1.1em; }
.markdown-renderer h5 { font-size: 1em; }
.markdown-renderer h6 { font-size: 0.9em; color: #4a5568; } /* h6 使用稍浅的深灰色 */

/* 引用块样式 */
.markdown-renderer blockquote {
  padding: 0 1em;
  color: #4a5568; /* 引用块使用稍浅的深灰色 */
  border-left: 0.25em solid #d0d7de;
  margin: 0 0 16px 0;
}

.markdown-renderer blockquote p {
  margin-top: 0;
  margin-bottom: 0;
}

/* 段落样式 */
.markdown-renderer p {
  margin-top: 0;
  margin-bottom: 1em;
  text-align: left;
  word-break: normal;
  overflow-wrap: break-word;
  hyphens: none;
  line-height: 1.6;
  color: #1a202c; /* 深色文字 */
}

/* 列表样式 */
.markdown-renderer ul,
.markdown-renderer ol {
  text-align: left;
  padding-left: 2em;
  margin-top: 0;
  margin-bottom: 1em;
  color: #1a202c; /* 确保列表容器也有颜色 */
}

.markdown-renderer ul li,
.markdown-renderer ol li {
  margin-bottom: 0.25em;
  color: #1a202c; /* 注意 修复：明确设置列表项文字颜色为深色 */
  line-height: 1.6;
}

/* 确保列表项的标记（圆点/数字）也是深色 */
.markdown-renderer ul li::marker,
.markdown-renderer ol li::marker {
  color: #1a202c;
}

/* 嵌套列表样式 */
.markdown-renderer ul ul,
.markdown-renderer ul ol,
.markdown-renderer ol ul,
.markdown-renderer ol ol {
  margin-top: 0.25em;
  margin-bottom: 0.25em;
}

/* 表格样式 */
.markdown-renderer table {
  border-collapse: collapse;
  margin: 1em 0;
  display: block;
  width: max-content;
  max-width: 100%;
  overflow: auto;
  text-align: left;
  border-spacing: 0;
  border: 1px solid #dfe2e5;
  border-radius: 6px;
}

.markdown-renderer table th,
.markdown-renderer table td {
  border: 1px solid #dfe2e5;
  padding: 6px 13px;
  color: #1a202c;
}

.markdown-renderer table th {
  font-weight: 600;
  background-color: #f6f8fa;
  color: #1a202c;
}

.markdown-renderer table tr {
  background-color: #fff;
  border-top: 1px solid #c6cbd1;
}

.markdown-renderer table tr:nth-child(2n) {
  background-color: #f6f8fa;
}

/* 图片样式 */
.markdown-renderer img {
  max-width: 100%;
  box-sizing: content-box;
  background-color: #fff;
  border-radius: 6px;
  box-shadow: 0 1px 2px rgba(0,0,0,0.1);
}

/* 分隔线样式 */
.markdown-renderer hr {
  height: 0.25em;
  padding: 0;
  margin: 24px 0;
  background-color: #e1e4e8;
  border: 0;
  border-radius: 0.125em;
}

/* 代码块样式增强 */

.code-block-container {
  position: relative;
  margin: 1.5em 0;
  border-radius: 12px;
  background: linear-gradient(180deg, #fafbff 0%, #f4f7fb 100%);
  border: 1px solid rgba(148, 163, 184, 0.28);
  box-shadow: 0 14px 30px -20px rgba(15, 23, 42, 0.35);
  overflow: hidden;
}

.code-block-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 0.65em 1.05em;
  background: rgba(255, 255, 255, 0.9);
  border-bottom: 1px solid rgba(148, 163, 184, 0.22);
  font-size: 0.75rem;
  letter-spacing: 0.06em;
  text-transform: uppercase;
  color: #4a5568;
}

.code-block-language {
  font-weight: 600;
  color: #2d3748;
  background: rgba(74, 144, 226, 0.14);
  border: 1px solid rgba(74, 144, 226, 0.3);
  border-radius: 8px;
  padding: 0.2em 0.7em;
  letter-spacing: 0.04em;
}

.code-block-copy-button {
  border: 1px solid rgba(148, 163, 184, 0.38);
  background: rgba(255, 255, 255, 0.85);
  color: #4a5568;
  border-radius: 8px;
  padding: 0.3em 0.9em;
  font-size: 0.75rem;
  cursor: pointer;
  transition: all 0.2s ease;
  display: inline-flex;
  align-items: center;
  gap: 0.35em;
  box-shadow: 0 4px 12px -10px rgba(74, 144, 226, 0.8);
}

.code-block-copy-button:hover {
  background: rgba(123, 182, 246, 0.18);
  border-color: rgba(74, 144, 226, 0.4);
  transform: translateY(-1px);
}

.code-block-copy-button:active {
  transform: translateY(0);
}

.code-block-copy-button.copied {
  background: rgba(72, 187, 120, 0.18);
  color: #166534;
  border-color: rgba(72, 187, 120, 0.35);
}

.code-block-copy-button.error {
  background: rgba(245, 101, 101, 0.18);
  color: #9b1c1c;
  border-color: rgba(245, 101, 101, 0.35);
}

.code-block {
  background-color: transparent;
  color: inherit;
  border-radius: 0;
  padding: 1.15em 1.35em;
  overflow: auto;
  margin: 0;
  line-height: 1.65;
  font-size: 0.92rem;
  border-top: 1px solid rgba(148, 163, 184, 0.16);
  font-family: var(--font-mono);
}

.markdown-renderer code {
  background-color: rgba(15, 23, 42, 0.08);
  border-radius: 6px;
  padding: 0.2em 0.45em;
  font-size: 0.9rem;
  font-family: var(--font-mono);
  color: #0f172a;
}

.markdown-renderer pre code {
  background-color: transparent;
  padding: 0;
  font-size: 1rem;
}

/* KaTeX 渲染：为块级公式添加垂直间距，并优化滚动 */
.markdown-renderer .katex-display {
  display: block; /* 确保作为块级元素，以便应用垂直外边距 */
  text-align: left;
  overflow-x: auto;
  overflow-y: auto;
  width: 100%; /* 确保宽度为 100% */;
  -webkit-overflow-scrolling: touch;
  padding: 0.5em 0.25em; /* 增加内边距 */
  margin-top: 1em;    /* 添加上外边距，解决与上方元素的重叠 */
  margin-bottom: 1em; /* 添加下外边距，解决与下方元素的重叠 */
  white-space: normal;
}

/* 流式输出期间隐藏图片，避免不完整URL导致闪烁 */
.markdown-renderer.streaming-mode img {
  display: none;
}
</style>
