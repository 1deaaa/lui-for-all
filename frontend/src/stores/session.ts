import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import axios from 'axios'
import { getLocale, translate } from '@/i18n'
import type {
  ApprovalBlock,
  Message,
  RuntimeEventItem,
  Session,
  SSEEvent,
  TaskRun,
  UIBlock,
} from '@/vite-env.d'

export const useSessionStore = defineStore('session', () => {
  const t = translate

  const currentSession = ref<Session | null>(null)
  const historyList = ref<Session[]>([])
  const historyLoading = ref(false)
  const messages = ref<Message[]>([])
  const currentTaskRun = ref<TaskRun | null>(null)
  const uiBlocks = ref<UIBlock[]>([])
  const loading = ref(false)
  const isStreaming = ref(false)
  const error = ref<string | null>(null)
  const eventSource = ref<EventSource | null>(null)
  const progressPercent = ref(0)
  const progressMessage = ref('')
  const runtimeEvents = ref<RuntimeEventItem[]>([])
  const runtimeEventsByTaskRun = ref<Record<string, RuntimeEventItem[]>>({})
  const streamingMessageId = ref<string | null>(null)  // 正文消息 ID
  const streamingThoughtId = ref<string | null>(null)   // 推理消息 ID
  const currentTaskRunId = ref<string | null>(null)
  // 任务终态后进度条自动收起（避免永久滞留一条空白/100% 条）；新任务开始时复位。
  const progressDismissed = ref(false)
  const stopLoading = ref(false)
  const stopRequested = ref(false)
  // 当前任务流式期间收集的 HTTP 调用记录
  const pendingHttpCalls = ref<NonNullable<import('@/vite-env.d').Message['metadata']>['http_calls']>([])
  // 滚动回调（由 ChatPage 注入）
  const _scrollToBottomFn = ref<(() => void) | null>(null)

  const messageCount = computed(() => messages.value.length)

  /** 注册滚动到底部函数（由 ChatPage 在 onMounted 时注入） */
  function registerScrollFn(fn: () => void) {
    _scrollToBottomFn.value = fn
  }

  function _scrollToBottom() {
    _scrollToBottomFn.value?.()
  }

  async function createSession(projectId: string) {
    loading.value = true
    error.value = null
    try {
      const response = await axios.post('/api/sessions/', {
        project_id: projectId,
      })
      currentSession.value = {
        id: response.data.session_id,
        project_id: projectId,
        status: response.data.status,
        created_at: new Date().toISOString(),
        updated_at: new Date().toISOString(),
      }
      messages.value = []
      uiBlocks.value = []
      runtimeEvents.value = []
      return currentSession.value
    } catch (e: any) {
      error.value = e.message || t('sessionStore.createSessionFailed')
      console.error('创建会话失败:', e)
      throw e
    } finally {
      loading.value = false
    }
  }

  async function sendMessage(content: string) {
    if (!currentSession.value) {
      error.value = t('sessionStore.noActiveSession')
      return
    }

    const userMessage: Message = {
      id: `temp-${Date.now()}`,
      role: 'user',
      content,
      created_at: new Date().toISOString(),
    }
    messages.value.push(userMessage)

    // 立即滚动到底部（显示用户消息）
    _scrollToBottom()

    loading.value = true
    error.value = null

    // 会话标题：取前 20 字同步到 historyList（与流式执行并行，不再等同步接口返回）
    if (currentSession.value && !currentSession.value.title) {
      const autoTitle = content.slice(0, 20)
      currentSession.value = { ...currentSession.value, title: autoTitle }
      const idx = historyList.value.findIndex(s => s.id === currentSession.value!.id)
      if (idx !== -1) {
        historyList.value.splice(idx, 1, { ...historyList.value[idx], title: autoTitle })
      }
    }

    try {
      // 真流式发送：POST /api/chat/stream 在执行期间增量推送事件帧，
      // 前端边收边渲染（思考/正文逐字增长）。此前走同步 POST /sessions/{id}/messages
      // 必须等整轮跑完（实测 16s）才返回、再连 SSE 回放，表现为长时间「AI 处理中」
      // 后一次性弹出全部结果——那不是流式。审批恢复（resume）仍走 EventSource，
      // 语义不变。
      await streamChatMessage(content, currentSession.value.id, currentSession.value.project_id)
    } catch (e: any) {
      error.value = e.message || t('sessionStore.sendMessageFailed')
      console.error('发送消息失败:', e)
      throw e
    } finally {
      loading.value = false
    }
  }

  // streamChatMessage 以 fetch 增量读取 /api/chat/stream 的 SSE 帧，
  // 逐帧喂给 handleSSEEvent（与 EventSource 路径共用同一套渲染逻辑）。
  // 后端 streamLive 每 25ms 轮询已落账事件增量推送，帧到达即渲染，
  // 因此思考与正文都能在生成中逐字增长，而不是终态一次性弹出。
  async function streamChatMessage(content: string, sessionID: string, projectID: string) {
    // 关闭可能残留的旧 EventSource，避免两路事件流交叉写入同一消息列表。
    closeEventStream()
    isStreaming.value = true
    stopRequested.value = false
    stopLoading.value = false
    progressDismissed.value = false
    progressPercent.value = 0
    progressMessage.value = t('sessionStore.requestAccepted')
    runtimeEvents.value = []
    pendingHttpCalls.value = []
    uiBlocks.value = []
    streamingMessageId.value = null
    streamingThoughtId.value = null
    currentTaskRunId.value = null

    const jwt = localStorage.getItem('lui_jwt') || ''
    const res = await fetch('/api/chat/stream', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        ...(jwt ? { Authorization: `Bearer ${jwt}` } : {}),
      },
      body: JSON.stringify({
        project_id: projectID,
        session_id: sessionID,
        content,
        locale: getLocale(),
      }),
    })
    if (!res.ok || !res.body) {
      const detail = await res.text().catch(() => '')
      throw new Error(detail || `HTTP ${res.status}`)
    }
    const reader = res.body.getReader()
    const decoder = new TextDecoder()
    let buffer = ''
    for (;;) {
      const { done, value } = await reader.read()
      if (done) break
      buffer += decoder.decode(value, { stream: true })
      let sep = buffer.indexOf('\n\n')
      while (sep !== -1) {
        const rawFrame = buffer.slice(0, sep)
        buffer = buffer.slice(sep + 2)
        handleFrame(rawFrame)
        sep = buffer.indexOf('\n\n')
      }
    }
    // 尾帧（无双换行结尾的最后一帧）兜底处理一次
    if (buffer.trim()) handleFrame(buffer)
  }

  // handleFrame 解析一帧 SSE 文本（event:/data: 行），转交统一事件处理器。
  function handleFrame(rawFrame: string) {
    let eventName = ''
    let dataText = ''
    for (const line of rawFrame.split('\n')) {
      const trimmed = line.trim()
      if (trimmed.startsWith('event:')) eventName = trimmed.slice(6).trim()
      else if (trimmed.startsWith('data:')) dataText += trimmed.slice(5).trim()
    }
    if (!dataText || dataText === 'undefined') return
    try {
      const data = JSON.parse(dataText)
      handleSSEEvent({ event: eventName || data.event || '', ...data })
      if (data.task_run_id) currentTaskRunId.value = data.task_run_id
      if (data.task_run_id && !currentTaskRun.value) {
        currentTaskRun.value = {
          id: data.task_run_id,
          session_id: data.session_id || currentSession.value?.id || '',
          project_id: data.project_id || currentSession.value?.project_id || '',
          user_message: '',
          status: 'running',
          trace_id: '',
          created_at: new Date().toISOString(),
        }
      }
    } catch (e) {
      console.error('解析流式帧失败:', rawFrame, e)
    }
  }

  async function stopCurrentTask(reason?: string) {
    const sessionId = currentSession.value?.id
    const taskRunId = currentTaskRunId.value || currentTaskRun.value?.id || null

    if (!sessionId || !taskRunId || stopLoading.value) {
      return false
    }

    stopLoading.value = true
    try {
      await axios.post(`/api/sessions/${sessionId}/task-runs/${taskRunId}/stop`, {
        reason: reason || t('sessionStore.stopByUserReason'),
      })
      stopRequested.value = true
      progressMessage.value = t('sessionStore.stopRequested')
      pushRuntimeEvent({
        id: `stop-${Date.now()}-${Math.random()}`,
        type: 'task_stop_requested',
        title: t('sessionStore.stopRequested'),
        detail: t('sessionStore.stopProcessing'),
        status: 'running',
        created_at: new Date().toISOString(),
      })
      return true
    } catch (e: any) {
      error.value = t('sessionStore.stopRequestFailed', {
        reason: e?.response?.data?.detail || e?.message || t('common.unknown'),
      })
      stopRequested.value = false
      return false
    } finally {
      stopLoading.value = false
    }
  }

  function pushRuntimeEvent(event: RuntimeEventItem) {
    runtimeEvents.value.push(event)
    if (runtimeEvents.value.length > 30) {
      runtimeEvents.value.splice(0, runtimeEvents.value.length - 30)
    }
    if (currentTaskRunId.value) {
      const key = currentTaskRunId.value
      if (!runtimeEventsByTaskRun.value[key]) {
        runtimeEventsByTaskRun.value[key] = []
      }
      runtimeEventsByTaskRun.value[key].push(event)
    }
  }

  function startEventStream(taskRunId: string, resumeOpts?: { resumeWriteId?: string, resumeBatchId?: string, resumeAction: string, approvedIds?: string[] }) {
    if (eventSource.value) {
      eventSource.value.close()
    }

    const params = new URLSearchParams({
      task_run_id: taskRunId,
      locale: getLocale(),
    })

    if (resumeOpts) {
      params.set('resume_write_id', resumeOpts.resumeWriteId || '')
      params.set('resume_action', resumeOpts.resumeAction)
      if (resumeOpts.resumeBatchId) {
        params.set('resume_batch_id', resumeOpts.resumeBatchId)
      }
      if (resumeOpts.approvedIds) {
        params.set('resume_approved_ids', resumeOpts.approvedIds.join(','))
      }
    }

    // EventSource 不支持自定义 header，通过 query parameter 传递 JWT
    const jwt = localStorage.getItem('lui_jwt')
    if (jwt) {
      params.set('token', jwt)
    }

    const url = `/api/sessions/${currentSession.value?.id}/events/stream?${params.toString()}`

    eventSource.value = new EventSource(url)
    isStreaming.value = true
    stopRequested.value = false
    stopLoading.value = false
    progressDismissed.value = false
    progressPercent.value = 0
    progressMessage.value = resumeOpts ? t('sessionStore.approvedActionRunning') : t('sessionStore.requestAccepted')
    runtimeEvents.value = []
    if (!resumeOpts) {
      // 全新任务：清空临时状态（uiBlocks不清，审批记录已嵌入messages）
      pendingHttpCalls.value = []
      uiBlocks.value = []
      streamingMessageId.value = null
      streamingThoughtId.value = null
    }
    // resume 模式：保留审批面板和已有流式消息索引
    currentTaskRunId.value = taskRunId

    const register = (eventName: string) => {
      eventSource.value?.addEventListener(eventName, (rawEvent) => {
        const event = rawEvent as MessageEvent
        if (event.data === undefined || event.data === null) return
        if (event.data === 'undefined') {
          console.warn(`[Diagnostics] Received exact string 'undefined' for event ${eventName}. rawEvent:`, rawEvent)
          return
        }

        try {
          const data = JSON.parse(event.data)
          handleSSEEvent({ event: eventName, ...data })
        } catch (e) {
          console.error(`解析 SSE 事件失败 [${eventName}]: raw data was:`, event.data, e)
        }
      })
    }

    eventSource.value.onmessage = (event) => {
      if (event.data === undefined || event.data === null) return
      if (event.data === 'undefined') return
      
      try {
        const data: SSEEvent = JSON.parse(event.data)
        handleSSEEvent(data)
      } catch (e) {
        console.error('解析 SSE 事件失败:', event.data, e)
      }
    }

    ;[
      'session_started',
      'task_started',
      'task_progress',
      'node_completed',
      'tool_started',
      'tool_completed',
      'ui_block_emitted',
      'token_emitted',
      'thought_emitted',
      'approval_required',
      'write_approval_required',
      'agentic_iteration',
      'approval_pending',
      'task_completed',
      'error',
    ].forEach(register)

    eventSource.value.onerror = (e) => {
      // 如果 isStreaming 已经是 false，说明已通过 approval_pending 事件正常处理，不当作错误
      if (!isStreaming.value) return

      // 主动停止任务后，SSE 被后端关闭属于正常行为
      if (stopRequested.value) {
        closeEventStream()
        progressMessage.value = t('sessionStore.taskCancelled')
        return
      }

      console.error('SSE 连接错误:', e)

      // 检查是否是因为审批中断导致的正常关闭
      const isExpectedPause = messages.value.some(m =>
        m.role === 'confirmation' && !m.approvalBlock?.resolved_action
      )

      if (!isExpectedPause && !error.value) {
        error.value = t('sessionStore.sseDisconnected')
      }

      if (eventSource.value) {
        eventSource.value.close()
        eventSource.value = null
      }
      isStreaming.value = false
    }
  }

  /** 在 messages 中找到对应 confirmation 消息并标记为已决策 */
  function markApprovalResolved(batchId: string | undefined, approvalId: string | undefined, action: 'approved' | 'rejected') {
    const idx = messages.value.findIndex(m =>
      m.role === 'confirmation' && (
        (batchId && m.approvalBlock?.batch_id === batchId) ||
        (approvalId && m.approvalBlock?.approval_id === approvalId)
      )
    )
    if (idx !== -1) {
      const old = messages.value[idx]
      messages.value.splice(idx, 1, {
        ...old,
        approvalBlock: { ...old.approvalBlock!, resolved_action: action }
      })
    }
  }

  function handleSSEEvent(event: SSEEvent) {
    switch (event.event) {
      case 'task_started':
        currentTaskRun.value = currentTaskRun.value
          ? { ...currentTaskRun.value, status: 'running' }
          : currentTaskRun.value
        stopRequested.value = false
        progressMessage.value = t('sessionStore.taskStarted')
        // 每轮任务开始强制重置流式占位：上一轮的 streamingMessageId/
        // streamingThoughtId 若残留，后续 thought_emitted 会被合并逻辑误挂到
        // 已完成的历史消息上（表现为新一轮没有思考面板、思考串到旧回复下）。
        streamingMessageId.value = null
        streamingThoughtId.value = null
        break

      case 'token_emitted': {
        // 兼容历史字段名：上游 delta 若曾用 text，这里一并读取，避免正文流为空。
        const piece = (event.token || event.text || '') as string
        if (!streamingMessageId.value) {
          // 若思考已占位为独立消息，正文应续写到同一条消息下（与落账的单条
          // assistant 消息+metadata.thought 形状一致，避免刷新后一分为二）。
          // 必须校验占位消息属于当前任务轮次，否则上一轮残留 id 会被误续写。
          const thoughtIdx = streamingThoughtId.value
            ? messages.value.findIndex((m) => m.id === streamingThoughtId.value
                && (event.task_run_id ? m.task_run_id === event.task_run_id : true))
            : -1
          if (thoughtIdx !== -1) {
            const old = messages.value[thoughtIdx]
            messages.value.splice(thoughtIdx, 1, { ...old, content: old.content + piece })
            streamingMessageId.value = old.id
          } else {
            const newId = `assistant-${Date.now()}`
            messages.value.push({
              id: newId,
              role: 'assistant',
              content: piece,
              task_run_id: event.task_run_id,
              created_at: new Date().toISOString(),
            })
            streamingMessageId.value = newId
          }
        } else {
          const idx = messages.value.findIndex((m) => m.id === streamingMessageId.value)
          if (idx !== -1) {
            const old = messages.value[idx]
            messages.value.splice(idx, 1, { ...old, content: old.content + piece })
          }
        }
        _scrollToBottom()
        break
      }

      case 'thought_emitted': {
        // 契约字段为 token（API_REFERENCE）；兼容历史误发的 text，避免思考面板空白。
        const piece = (event.token || event.text || '') as string
        if (!streamingThoughtId.value) {
          // 正文可能先于思考到达（少数网关次序）：思考应挂到已有正文消息上，
          // 而不是另起一条空正文消息；同样必须校验属于当前任务轮次，
          // 防止上一轮残留的正文消息 id 把本轮思考误挂到历史回复下。
          if (streamingMessageId.value) {
            const idx = messages.value.findIndex((m) => m.id === streamingMessageId.value
              && (event.task_run_id ? m.task_run_id === event.task_run_id : true))
            if (idx !== -1) {
              const old = messages.value[idx]
              messages.value.splice(idx, 1, { ...old, thought: (old.thought || '') + piece })
              streamingThoughtId.value = old.id
              _scrollToBottom()
              break
            }
          }
          const newId = `assistant-thought-${Date.now()}`
          messages.value.push({
            id: newId,
            role: 'assistant',
            content: '',
            thought: piece,
            task_run_id: event.task_run_id,
            created_at: new Date().toISOString(),
          })
          streamingThoughtId.value = newId
        } else {
          const idx = messages.value.findIndex((m) => m.id === streamingThoughtId.value)
          if (idx !== -1) {
            const old = messages.value[idx]
            messages.value.splice(idx, 1, { ...old, thought: (old.thought || '') + piece })
          }
        }
        _scrollToBottom()
        break
      }

      case 'task_progress':
        progressPercent.value = Math.min(100, Math.max(0, Math.round((event.progress || 0) * 100)))
        progressMessage.value = event.message || t('sessionStore.progressDefault')
        pushRuntimeEvent({
          id: `progress-${Date.now()}-${Math.random()}`,
          type: 'progress',
          title: event.node_name || t('sessionStore.eventTitleUnknown'),
          detail: event.message,
          status: 'running',
          created_at: new Date().toISOString(),
        })
        break

      case 'node_completed':
        pushRuntimeEvent({
          id: `node-${Date.now()}-${Math.random()}`,
          type: 'node_completed',
          title: t('sessionStore.progressNodeDone', { node: event.node_name || '-' }),
          detail: t('sessionStore.progressOverall', { progress: Math.round((event.progress || 0) * 100) }),
          status: 'completed',
          created_at: new Date().toISOString(),
        })
        break

      case 'tool_started':
        pushRuntimeEvent({
          id: `tool-start-${Date.now()}-${Math.random()}`,
          type: 'tool_started',
          title: event.title || t('sessionStore.toolStarted'),
          detail: event.detail,
          status: 'running',
          created_at: new Date().toISOString(),
        })
        break

      case 'tool_completed': {
        const routeId: string = event.route_id || ''
        let httpMethod = ''
        let httpPath = routeId
        
        if (routeId.includes(' ')) {
          const parts = routeId.split(' ')
          httpMethod = parts[0].toUpperCase()
          httpPath = parts.slice(1).join(' ')
        } else if (routeId.includes(':')) {
          const parts = routeId.split(':')
          httpMethod = parts[0].toUpperCase()
          httpPath = parts.slice(1).join(':')
        }
        const sc: number | undefined = event.status_code
        if (sc) {
          pendingHttpCalls.value = [
            ...(pendingHttpCalls.value || []),
            { method: httpMethod, url: httpPath, status_code: sc },
          ]
        }
        pushRuntimeEvent({
          id: `tool-done-${Date.now()}-${Math.random()}`,
          type: 'tool_completed',
          title: event.title || t('sessionStore.toolCompleted'),
          detail: event.detail,
          status: sc && sc >= 400 ? 'failed' : 'completed',
          status_code: sc,
          method: httpMethod || undefined,
          url: httpPath || undefined,
          created_at: new Date().toISOString(),
        })
        break
      }

      case 'task_completed': {
        const httpCallsSnapshot = pendingHttpCalls.value?.length ? [...pendingHttpCalls.value] : undefined
        pendingHttpCalls.value = []
        if (event.summary) {
          // 同轮去重：优先按 task_run_id 找已渲染的助手消息（流式占位与思考占位可能
          // 是同一条，也可能被错误地拆成两条——此前终态在流式消息与思考占位之间
          // 找不到目标时会新建一条助手消息，与流式半截拼凑件并存，表现为同一轮
          // 出现两条回复、公式一好一坏）。这里先按 task_run_id 收敛到唯一一条。
          let targetIdx = streamingMessageId.value
            ? messages.value.findIndex(m => m.id === streamingMessageId.value)
            : -1
          if (targetIdx === -1 && streamingThoughtId.value) {
            targetIdx = messages.value.findIndex(m => m.id === streamingThoughtId.value)
          }
          if (targetIdx === -1 && event.task_run_id) {
            targetIdx = messages.value.findIndex(m => m.role === 'assistant' && m.task_run_id === event.task_run_id)
          }
          if (targetIdx !== -1) {
            const old = messages.value[targetIdx]
            // 同轮若被拆成两条（一条只有思考、一条只有正文半截），把思考合并进来后
            // 删除多余的那条，保证一轮只有一个助手气泡。
            let mergedThought = old.thought || old.metadata?.thought || ''
            for (let i = messages.value.length - 1; i >= 0; i--) {
              const m = messages.value[i]
              if (i !== targetIdx && m.role === 'assistant' && event.task_run_id && m.task_run_id === event.task_run_id) {
                mergedThought = mergedThought || m.thought || m.metadata?.thought || ''
                if (!old.content && m.content) {
                  // 目标条为空时以同轮另一条的正文为准
                  messages.value[targetIdx] = { ...messages.value[targetIdx], content: m.content }
                }
                messages.value.splice(i, 1)
                if (i < targetIdx) targetIdx--
              }
            }
            const cur = messages.value[targetIdx]
            // 流式分片已拼出完整正文时绝不再用 summary 覆盖/续写（分片与摘要同为全文时
            // 续写会把同一句话渲染两遍）；仅当正文为空才回填摘要，并以完整摘要为准
            // 纠正流式半截公式（半截分片可能把 \frac 拆散）。
            const nextContent = cur.content && cur.content.length >= event.summary.length * 0.9
              ? cur.content
              : event.summary
            messages.value.splice(targetIdx, 1, {
              ...cur,
              content: nextContent,
              thought: mergedThought || cur.thought,
              metadata: httpCallsSnapshot ? { http_calls: httpCallsSnapshot, thought: mergedThought || cur.thought } : (mergedThought || cur.thought ? { thought: mergedThought || cur.thought } : cur.metadata),
            })
          } else {
            messages.value.push({
              id: `assistant-${Date.now()}`,
              role: 'assistant',
              content: event.summary,
              task_run_id: event.task_run_id,
              created_at: new Date().toISOString(),
              metadata: httpCallsSnapshot ? { http_calls: httpCallsSnapshot } : undefined,
            })
          }
        }
        currentTaskRun.value = currentTaskRun.value
          ? { ...currentTaskRun.value, status: 'completed', summary_text: event.summary }
          : currentTaskRun.value
        stopRequested.value = false
        progressPercent.value = 100
        progressMessage.value = t('sessionStore.taskCompleted')
        isStreaming.value = false
        streamingMessageId.value = null
        streamingThoughtId.value = null
        closeEventStream()
        scheduleProgressDismiss()
        // 任务完成后滚动到最底部
        _scrollToBottom()
        break
      }

      case 'ui_block_emitted': {
        if (!event.block_data) break
        const block = event.block_data as UIBlock
        // resume（审批恢复）会重放同一批 block，按 (task_run_id, block_index) 去重，
        // 避免同一结果渲染两遍；新任务的块则正常追加。
        const runId = (event as any).task_run_id || currentTaskRunId.value || ''
        const idx = (event as any).block_index
        const key = `${runId}:${idx ?? block.id ?? ''}`
        const exists = uiBlocks.value.some((b: any) => b._blockKey === key)
        if (!exists) {
          uiBlocks.value.push({ ...block, _blockKey: key } as UIBlock)
        }
        break
      }

      case 'write_approval_required': {
        // 将审批面板嵌入消息流，固定在当前位置
        const approvalBlock: ApprovalBlock = {
          block_type: 'confirm_panel',
          batch_id: (event as any).batch_id,
          items: (event as any).items,
          approval_id: (event as any).write_id,
          title:
            (event as any).title ||
            t('confirmPanel.messages.defaultTitle', {
              method: (event as any).method || '',
              path: (event as any).path || '',
            }),
          description: (event as any).reasoning || t('confirmPanel.messages.defaultDescription'),
          risk_level: (event as any).safety_level === 'critical' ? 'critical' : 'warning',
          route_id: (event as any).route_id,
          parameters: (event as any).parameters,
        }
        const msgId = `confirmation-${(event as any).batch_id || Date.now()}`
        // 幂等：避免 resume 时重复插入同一个审批面板
        const already = messages.value.find(m => m.id === msgId)
        if (!already) {
          messages.value.push({
            id: msgId,
            role: 'confirmation',
            content: '',
            task_run_id: event.task_run_id,
            created_at: new Date().toISOString(),
            approvalBlock,
          })
          _scrollToBottom()
        }
        break
      }

      case 'agentic_iteration':
        pushRuntimeEvent({
          id: `iteration-${Date.now()}-${Math.random()}`,
          type: 'progress',
          title: t('sessionStore.iterationStarted', { iteration: (event as any).iteration }),
          detail: t('sessionStore.iterationDetail'),
          status: 'running',
          created_at: new Date().toISOString()
        })
        break

      case 'approval_required':
        // 旧版审批面板（兼容）
        messages.value.push({
          id: `confirmation-legacy-${Date.now()}`,
          role: 'confirmation',
          content: '',
          task_run_id: event.task_run_id,
          created_at: new Date().toISOString(),
          approvalBlock: {
            block_type: 'confirm_panel',
            approval_id: (event as any).approval_id,
            title: (event as any).title || t('sessionStore.approvalTitle'),
            description: (event as any).description || t('sessionStore.approvalDescription'),
            risk_level: (event as any).risk_level || 'warning',
          }
        })
        _scrollToBottom()
        break

      case 'error':
        if ((event as any).error_code === 'APPROVAL_REQUIRED') {
            break
        }

        if ((event as any).error_code === 'TASK_CANCELLED') {
          const cancelMessage = event.error_message || t('sessionStore.taskCancelled')
          currentTaskRun.value = currentTaskRun.value
            ? { ...currentTaskRun.value, status: 'cancelled', error: cancelMessage }
            : currentTaskRun.value
          error.value = null
          progressPercent.value = 0
          progressMessage.value = t('sessionStore.taskCancelled')
          stopRequested.value = false
          isStreaming.value = false
          streamingMessageId.value = null
          streamingThoughtId.value = null
          pushRuntimeEvent({
            id: `cancelled-${Date.now()}-${Math.random()}`,
            type: 'task_cancelled',
            title: t('sessionStore.taskCancelled'),
            detail: cancelMessage,
            status: 'cancelled',
            created_at: new Date().toISOString(),
          })
          closeEventStream()
          scheduleProgressDismiss()
          break
        }

        stopRequested.value = false
        error.value = event.error_message || t('sessionStore.taskError')
        currentTaskRun.value = currentTaskRun.value
          ? { ...currentTaskRun.value, status: 'failed', error: error.value || undefined }
          : currentTaskRun.value
        isStreaming.value = false
        closeEventStream()
        scheduleProgressDismiss()
        break

      case 'approval_pending':
        // 图因 interrupt 暂停，SSE 将由后端关闭
        isStreaming.value = false
        progressPercent.value = 0
        progressMessage.value = t('sessionStore.waitingApproval')
        closeEventStream()
        _scrollToBottom()
        break

      default:
        console.log('收到 SSE 事件:', event)
    }
  }

  function closeEventStream() {
    if (eventSource.value) {
      eventSource.value.close()
      eventSource.value = null
    }
    isStreaming.value = false
    stopLoading.value = false
  }

  // 任务进入终态后短暂停留再收起进度条，避免截图里永久滞留的空白/100% 条；
  // 新任务开始（startEventStream）会把 progressDismissed 复位。
  let _progressDismissTimer: ReturnType<typeof setTimeout> | null = null
  function scheduleProgressDismiss() {
    if (_progressDismissTimer) clearTimeout(_progressDismissTimer)
    _progressDismissTimer = setTimeout(() => {
      progressDismissed.value = true
      _progressDismissTimer = null
    }, 1200)
  }

  const HISTORY_CACHE_PREFIX = 'lui_history_'

  function _loadHistoryCache(projectId: string): Session[] {
    try {
      const raw = localStorage.getItem(HISTORY_CACHE_PREFIX + projectId)
      return raw ? JSON.parse(raw) : []
    } catch {
      return []
    }
  }

  function _saveHistoryCache(projectId: string, list: Session[]) {
    try {
      localStorage.setItem(HISTORY_CACHE_PREFIX + projectId, JSON.stringify(list))
    } catch {}
  }

  async function fetchHistory(projectId: string) {
    const cached = _loadHistoryCache(projectId)
    if (cached.length > 0) {
      historyList.value = cached
    } else {
      historyLoading.value = true
    }

    try {
      const response = await axios.get('/api/sessions/', { params: { project_id: projectId, limit: 50 } })
      const serverList: Session[] = response.data.sessions || []

      const changed =
        serverList.length !== historyList.value.length ||
        serverList.some((s, i) => {
          const c = historyList.value[i]
          return !c || c.id !== s.id || c.title !== s.title || c.updated_at !== s.updated_at
        })

      if (changed) {
        historyList.value = serverList
        _saveHistoryCache(projectId, serverList)
      }
    } catch (e: any) {
      console.error('获取历史会话失败:', e)
    } finally {
      historyLoading.value = false
    }
  }

  async function loadSession(sessionId: string) {
    closeEventStream()
    loading.value = true
    isStreaming.value = false
    try {
      const response = await axios.get(`/api/sessions/${sessionId}/messages`)
      messages.value = (response.data.messages || []).flatMap((m: any) => {
        const result: Message[] = []
        // 从 metadata 恢复审批面板（持久化的 confirmation 消息）
        if (m.role === 'system' && m.metadata?.approval_block) {
          result.push({
            id: m.id,
            role: 'confirmation',
            content: '',
            task_run_id: m.task_run_id,
            created_at: m.created_at,
            approvalBlock: m.metadata.approval_block as ApprovalBlock,
          })
        } else {
          result.push({
            ...m,
            thought: m.metadata?.thought,
          })
        }
        return result
      })
      uiBlocks.value = []
      runtimeEvents.value = []
      runtimeEventsByTaskRun.value = {}
      currentTaskRunId.value = null
    } catch (e: any) {
      error.value = e.message || t('sessionStore.loadingSessionFailed')
    } finally {
      loading.value = false
    }
  }

  function deleteSession(sessionId: string) {
    const projectId = historyList.value.find(s => s.id === sessionId)?.project_id
      || currentSession.value?.project_id
    historyList.value = historyList.value.filter(s => s.id !== sessionId)
    if (projectId) {
      _saveHistoryCache(projectId, historyList.value)
    }
    if (currentSession.value?.id === sessionId) {
      clearSession()
    }

    axios.delete(`/api/sessions/${sessionId}`).catch(e => {
      console.error('异步删除会话失败:', e)
    })
  }

  async function fetchMessages(sessionId: string) {
    loading.value = true
    try {
      const response = await axios.get(`/api/sessions/${sessionId}/messages`)
      messages.value = (response.data.messages || []).map((m: any) => ({
        ...m,
        thought: m.metadata?.thought,
      }))
    } catch (e: any) {
      error.value = e.message || t('sessionStore.fetchMessagesFailed')
      console.error('获取消息失败:', e)
    } finally {
      loading.value = false
    }
  }

  function clearSession() {
    closeEventStream()
    currentSession.value = null
    messages.value = []
    currentTaskRun.value = null
    uiBlocks.value = []
    error.value = null
    progressPercent.value = 0
    progressMessage.value = ''
    runtimeEvents.value = []
    runtimeEventsByTaskRun.value = {}
    currentTaskRunId.value = null
    stopLoading.value = false
    stopRequested.value = false
  }

  return {
    currentSession,
    historyList,
    historyLoading,
    messages,
    currentTaskRun,
    uiBlocks,
    loading,
    isStreaming,
    error,
    progressPercent,
    progressMessage,
    progressDismissed,
    runtimeEvents,
    runtimeEventsByTaskRun,
    stopLoading,
    stopRequested,
    messageCount,
    createSession,
    sendMessage,
    fetchMessages,
    fetchHistory,
    loadSession,
    deleteSession,
    clearSession,
    startEventStream,
    closeEventStream,
    stopCurrentTask,
    markApprovalResolved,
    registerScrollFn,
  }
})
