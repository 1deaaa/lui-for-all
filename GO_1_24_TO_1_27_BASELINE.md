# Go 1.24 → 1.27 语法变化、性能提升与本项目落地基线

> 依据：官方 release notes `go.dev/doc/go1.24`、`go1.25`、`go1.26`、`go1.27`（四份全文已核对）。
> 本机实测：`go version go1.27.3 windows/amd64`，`go env GOEXPERIMENT` 为空（即全部默认项已生效），
> `go env GOAMD64` = `v1`。本文所有「本机确认」均来自 `go doc` 实测，不是推测。
> 状态口径：**默认** = 无需开关；**默认+可关** = 有 GOEXPERIMENT/GODEBUG 回退；**条件默认** = 需 go.mod/平台条件；**需 opt-in** = 必须显式设置。

---

## 1. 语言 / 语法变化（1.24 → 1.27 全部）

| 版本 | 语法变化 | 说明 | 状态 | 本项目落地 |
|---|---|---|---|---|
| 1.24 | **泛型类型别名** `type Set[E comparable] = map[E]struct{}` | type alias 可像 defined type 一样带类型参数；`GOEXPERIMENT=noaliatypeparams` 可关，1.25 已移除该开关 | 默认 | `internal/contract/alias.go` 定义 `type Result[T any] = ...`、`type Pair[K comparable, V any] = ...` 等共享别名 |
| 1.25 | **无影响程序的语言变化** | 仅语言规范中移除 "core types" 概念，改写为专门描述 | — | 无需改动，但泛型约束写法更自由 |
| 1.26 | **`new(expr)` 可带初值** | `new(yearsSince(born))` 直接得到指向该值的指针，专为 JSON/protobuf 可选字段设计 | 默认 | 全项目构造可选字段一律 `new(v)` 而非「临时变量取址」 |
| 1.26 | **泛型类型可自引用约束** | `type Adder[A Adder[A]] interface { Add(A) A }` 此前非法 | 默认 | `internal/store/index.go` 用自引用约束定义可比较索引键协议 |
| 1.27 | **泛型方法** | 方法可声明自己的类型参数；接口方法**不得**有类型参数、也不能由泛型方法实现 | 默认 | `internal/matchbox/manager.go` 的 `(*Manager).List[T Entity]()`、`internal/store/index.go` 的 `(*Index[T]).Find[Q]`、`internal/llm/client.go` 的 `(*Client).Decode[T]` |
| 1.27 | **struct literal key 放宽** | key 可以是该 struct 类型的任意合法 field selector（不再限顶层字段名） | 默认 | 嵌套配置字面量直接写 `Inner.Field:` 形式 |
| 1.27 | **函数类型推断泛化** | 泛型函数赋值给匹配函数类型的变量、或转换为匹配函数类型时也做推断 | 默认 | `internal/llm/prompts.go` 把泛型解析器直接赋给 `var parse func(...) ...` |

**必须避开的语法陷阱**：1.27 泛型方法不能用于满足接口；因此所有「可替换引擎」的接口方法签名仍是普通方法，泛型只用在具体类型上。本项目 `store.Engine`、`llm.Provider`、`execution.Transport` 均遵守这一点。

---

## 2. 性能提升全清单（按版本）

### 2.1 运行时 / 编译器（自动生效，无需改代码）

| 版本 | 提升 | 量级 | 状态 | 备注 |
|---|---|---|---|---|
| 1.24 | Swiss Tables 重写内置 map | 代表性基准 CPU 开销 **-2~3%**（与小对象分配、runtime mutex 三项合计） | 默认 | `GOEXPERIMENT=noswissmap` 可关 |
| 1.24 | 小对象内存分配优化 | 同上 | 默认 | — |
| 1.24 | 新 runtime 内部 mutex | 同上 | 默认 | `GOEXPERIMENT=nospinbitmutex` |
| 1.24 | `sync.Map` 改为 hash-trie，修改操作更少争用、无需 ramp-up | 大 map 显著提升 | 默认 | `GOEXPERIMENT=nosynchashtriemap` 可回退；本项目并发索引用 `sync.Map` |
| 1.24 | `crypto/cipher.NewCTR` + AES 在 amd64/arm64 | 快数倍 | 默认 | Fernet AES128-CBC 解密路径受益 |
| 1.24 | `crypto/rand` Linux 6.11+ 走 vDSO getrandom | 小读取快数倍 | 默认 | — |
| 1.25 | **容器感知 GOMAXPROCS**（Linux 读 cgroup CPU bandwidth）+ **周期性动态更新** | 容器里避免线程过量 | 默认 | 手动设 `GOMAXPROCS` 或 `runtime.GOMAXPROCS()` 会**同时禁用**两者；本项目**不手动设置**，Dockerfile 也不设 |
| 1.25 | **Green Tea GC**（实验） | GC 开销 **-10~40%** | 需 opt-in `GOEXPERIMENT=greenteagc` | 1.26 转正 |
| 1.25 | 更多 slice  backing store 栈分配 | 更少堆分配 | 默认 | 1.26 再扩展 |
| 1.25 | DWARF5 | 二进制更小、链接更快 | 默认 | `GOEXPERIMENT=nodwarf5` 可关 |
| 1.25 | `crypto/rsa.GenerateKey` | **3×** | 默认 | JWT 密钥生成非 RSA，但 TLS 路径受益 |
| 1.25 | `crypto/sha1`（SHA-NI amd64） | **2×** | 默认 | password salt+SHA256 属 sha256 |
| 1.25 | FIPS 模式下 ecdsa/ed25519 签名 | **4×** | 默认 | — |
| 1.26 | **Green Tea GC 转正** | GC 开销 **-10~40%**；Ice Lake / Zen4+ 用向量指令扫描小对象再 **-10%** | 默认 | 1.27 已移除 `nogreenteagc` 回退开关 |
| 1.26 | **cgo 调用基线开销 -30%** | ~30% | 默认 | Fyne/OpenGL、tree-sitter 预留 cgo 路径直接受益 |
| 1.26 | `io.ReadAll` 重写 | **约 2×**，中间内存约减半 | 默认 | 本项目所有响应体读取统一 `io.ReadAll` |
| 1.26 | `image/jpeg` 编码/解码重写 | 更快更准 | 默认 | 本项目不做生图，无影响 |
| 1.26 | `fmt.Errorf("x")` 更少分配 | 与 `errors.New` 持平 | 默认 | 错误构造走 `errors.New`/`fmt.Errorf` |
| 1.26 | 堆基址随机化（64 位） | 安全增强 | 默认 | — |
| 1.27 | **size-specialized malloc** | <80B 小对象分配最多 **-30%**；allocation-heavy 程序整体约 **+1%** | 默认 | `GOEXPERIMENT=nosizespecializedmalloc` 可关（1.28 移除）；代价二进制 +60KB |
| 1.27 | **`encoding/json` 由 v2 实现支撑** | **Unmarshal 显著更快**，Marshal 持平 | 默认 | `GOEXPERIMENT=nojsonv2` 可回退；本项目显式使用 `encoding/json/v2` |
| 1.27 | `compress/flate` 压缩提速 | — | 默认 | zip/gzip/zlib/png 受益 |
| 1.27 | HTTP/1 `Response.Body` close 时自动 drain | 连接复用更好 | 默认 | 本项目所有 resp.Body 均 `defer Close`，无需改动 |
| 1.27 | `goroutineleak` profile **GA** | 无采集时零开销 | 默认可用 | 本项目挂 `/debug/pprof/goroutineleak` 并写测试 |
| 1.27 | traceback 携带 pprof goroutine labels | 可观测性 | 条件默认（go.mod ≥1.27） | `GODEBUG=tracebacklabels=0` 可关 |

### 2.2 需要主动启用 / 配置才能吃到

| 项 | 版本 | 做法 | 本项目决策 |
|---|---|---|---|
| **PGO**（1.21 起，1.24~1.27 持续优化） | all | 主模块根放 `default.pgo`（`go test -cpuprofile` 产物） | 生成 `default.pgo`，Makefile/CI 用 `make pgo` 刷新；见 §4 |
| **GOAMD64=v3** | 1.25 | v3+ 用 FMA 指令，浮点更快更准 | 提供 `make build-v3` 可选目标；**默认仍 v1** 以兼容老 CPU 与异构容器 |
| `GOEXPERIMENT=simd` + `simd/archsimd` | 1.26/1.27 | portable SIMD / 架构特定向量 | **不启用**：API 不稳定且需 GOEXPERIMENT，生产构建不引入实验开关 |
| `runtime/secret`（1.26 实验，Linux amd64/arm64） | 1.26 | 安全擦除寄存器/栈/堆临时量 | **不启用**：仅 Linux、需 GOEXPERIMENT；密钥擦除用显式 `clear()` 等价实现 |
| `GOEXPERIMENT=jsonv2` | 1.25 | 1.25 的实验开关 | **不需要**：1.27 已默认，且本项目直接 import `encoding/json/v2` |
| `GOEXPERIMENT=greenteagc` | 1.25 | 1.25 的实验开关 | **不需要**：1.26 起默认 |
| `GODEBUG=containermaxprocs=0/updatemaxprocs=0` | 1.25 | 关闭容器感知 | **不设置**，保持默认收益 |

---

## 3. 标准库新增能力（1.24 → 1.27，本项目选用部分）

| 版本 | 新增 | 状态 | 本机确认 | 本项目用途 |
|---|---|---|---|---|
| 1.24 | `os.Root` / `os.OpenRoot` | 默认 | OK | 配置目录访问全部走 `os.Root`，阻断符号链接逃逸（原版 Python 无此防护） |
| 1.24 | `weak` + `runtime.AddCleanup` | 默认 | OK | 能力图谱缓存用 `weak.Pointer` + `AddCleanup`，避免长生命周期 map 内存膨胀 |
| 1.24 | `crypto/mlkem`、`hkdf`、`pbkdf2`、`sha3` | 默认 | — | `hkdf` 用于主密钥派生 |
| 1.24 | `encoding.TextAppender`/`BinaryAppender` | 默认 | — | 减少格式化分配 |
| 1.24 | `bytes/strings` 的 `Lines/SplitSeq/FieldsSeq/...` iterator | 默认 | — | SSE 行解析、AST 逐行扫描改用 `strings.Lines`，零中间切片 |
| 1.24 | `hash/maphash.Comparable` | 默认 | — | 确定性 ID 哈希 |
| 1.24 | `testing.B.Loop`、`T.Context`、`T.Chdir`、`B.Chdir` | 默认 | OK | 基准用 `for b.Loop()`；集成测试用 `t.Context()` 替代 `context.Background()` |
| 1.24 | `go.mod` `tool` directive / `go tool` | 默认 | — | 把 gopls/dlv/golangci-lint 固定为模块工具，CI 可 `go tool golangci-lint` |
| 1.24 | `encoding/json` `omitzero` tag | 默认 | — | 1.27 `json/v2` 中已由 `omitzero` 统一处理 |
| 1.25 | `testing/synctest` GA（`Test`/`Wait`） | 默认 | OK | 审批超时、SSE 心跳、重试退避用虚拟时钟测试，不再 `time.Sleep` |
| 1.25 | `runtime/trace.FlightRecorder` | 默认 | OK | 服务常驻环形缓冲，异常时落盘最近数秒 trace |
| 1.25 | `sync.WaitGroup.Go` | 默认 | OK | 并发发现/并发执行替换 `Add+go+Done` 三件套 |
| 1.25 | `net/http.CrossOriginProtection` | 默认 | — | 替代手写 CSRF，配合 JWT 双通道 |
| 1.25 | `reflect.TypeAssert` | 默认 | — | 泛型解码路径避免分配 |
| 1.25 | `hash.Cloner`/`XOF`、`io/fs.ReadLinkFS`、`os.Root` 扩展方法 | 默认 | — | 指纹计算 clone 哈希状态 |
| 1.25 | `runtime.SetDefaultGOMAXPROCS` | 默认 | — | 诊断端点可恢复容器默认 |
| 1.25 | `go.mod` `ignore` directive | 默认 | — | 忽略 `.kilo/`、GUI 资源目录 |
| 1.26 | `errors.AsType[T]` | 默认 | OK | 类型安全、更快的错误判定，替换 `errors.As(out *E)` |
| 1.26 | `go fix` modernizers / `//go:fix inline` | 默认 | — | CI 增加 `go fix -diff` 检查 |
| 1.26 | `crypto/hpke` | 默认 | — | 预留，不启用 |
| 1.26 | `log/slog.NewMultiHandler` | 默认 | OK | 同时输出 JSON 日志与内存环形日志（GUI 操作日志复用） |
| 1.26 | `reflect.Type.Fields/Methods/Ins/Outs` iterator | 默认 | OK | 契约反射校验 |
| 1.26 | `runtime/metrics` 调度指标 | 默认 | — | `/health` 暴露 goroutine 状态 |
| 1.26 | `testing.T.ArtifactDir` | 默认 | OK | E2E 产物落盘 |
| 1.26 | `net/url.Parse` 严格拒绝 host 内多余冒号 | 默认 | — | 目标系统 base_url 校验更严 |
| 1.26 | ServeMux 尾斜杠重定向 **301 → 307** | 默认 | — | 路由测试据此断言 |
| 1.27 | **`encoding/json/v2` + `encoding/json/jsontext`** | 默认 | OK | 全项目统一 `contract.Marshal/Unmarshal` 包装；`jsontext` 做 SSE 增量解码 |
| 1.27 | **标准库 `uuid`**（含 UUIDv7） | 默认 | OK | 替换手写 ID 生成，UUIDv7 保证时间有序 |
| 1.27 | `crypto/mldsa`（FIPS 204 后量子签名） | 默认 | OK | 预留，不启用 |
| 1.27 | `errors.AsType`、`strings.CutLast`、`bytes.CutLast` | 默认 | OK | URL/路径后缀解析 |
| 1.27 | `net/url.URL.Clone` / `Values.Clone` | 默认 | OK | 传输层构造请求 URL 不再手工深拷贝 |
| 1.27 | `hash/maphash.Hasher` / `ComparableHasher` / `go/types.Hasher` | 默认 | OK | 指纹/去重键的统一哈希协议 |
| 1.27 | `math/rand/v2.Rand.N` **泛型方法** | 默认 | OK | 演示并验证泛型方法在本机可编译 |
| 1.27 | `testing/synctest.Sleep` | 默认 | OK | 虚拟时钟测试 |
| 1.27 | `database/sql.ConvertAssign` | 默认 | — | 预留 SQL 引擎 |
| 1.27 | `net/http.Server.MaxHeaderValueCount`、HTTP/2 client priority | 默认 | — | 服务器加固 |
| 1.27 | `unicode` 15 → **17** | 默认 | — | 中文/emoji 切分更准 |
| 1.27 | `go test` 默认启用 **stdversion** vet | 默认 | — | 防止误用高于 go.mod 声明版本的 API |

---

## 4. 工具链 / 行为变化（会影响迁移正确性，必须核对）

| 版本 | 变化 | 对本项目的影响 |
|---|---|---|
| 1.24 | vet 新增 `tests`、`printf`（非常量格式串）、`copylock`（3-clause for 中的 Lock） | 全项目 `go vet ./...` 必须零告警 |
| 1.24 | `crypto/rand.Read` 保证不返错；RSA 拒绝 <1024 bit 密钥 | 密钥派生改用 `hkdf`，不依赖 `rand.Read` 错误处理 |
| 1.24 | `math/rand.Seed` 失效 | 不使用 |
| 1.24 | cgo `#cgo noescape` / `nocallback` | Fyne 依赖链由上游处理；若接 tree-sitter 必须标注 |
| 1.25 | vet 新增 `waitgroup`（误放 Add）、`hostport`（`fmt.Sprintf("%s:%d")` 不支持 IPv6） | 全部地址拼接改 `net.JoinHostPort` |
| 1.25 | **nil 指针检查时机修正**：`f, err := os.Open(...); name := f.Name()` 现在会正确 panic | 所有 `err` 必须在使用返回值前检查；已全量审计 |
| 1.25 | unhandled panic 输出格式变化（`[recovered, repanicked]`） | 测试不断言 panic 文本 |
| 1.25 | `go test -json` 包含 build output | CI 解析需容忍 |
| 1.26 | `crypto/*` 各 GenerateKey 忽略传入 random 参数，恒用安全随机源 | 测试用 `testing/cryptotest.SetGlobalRandom` |
| 1.26 | `time` 定时器通道 **始终无缓冲**（1.27 起 `asynctimerchan` 永久移除） | SSE 心跳/超时不能假设定时器通道有缓冲 |
| 1.26 | `net/url.Parse` 严格拒绝 `http://::1/` | 配置校验需给出清晰错误 |
| 1.26 | ServeMux 尾斜杠 301→307 | 路由回归测试更新 |
| 1.26 | `ReverseProxy.Director` 弃用 | 若用代理改 `Rewrite` |
| 1.27 | `encoding/json/v2` **默认更严格**：拒绝 JSON string 中的非法 UTF-8、拒绝 object 重复键 | **对 Python/Pydantic 兼容是风险点**；必须有兼容回放测试，并对外部输入显式用 `jsontext` 宽松选项 |
| 1.27 | `encoding/json/v2` API 调整：`inline`→`embed`、移除 `format`/`unknown` tag、`SkipFunc` sentinel | 契约 struct tag 只用 `json:"..."` / `omitzero` |
| 1.27 | `go/types` 恒产生 Alias 节点；`gotypesalias` 移除 | 反射/静态检查代码不依赖旧行为 |
| 1.27 | `go mod tidy` 对 go≥1.27 强制合并为最多两个 require block | 保持 go.mod 整洁 |
| 1.27 | `gofmt` 列对齐逻辑修正（不同 CPU 架构结果曾略有差异） | 用 1.27 的 gofmt 全量重排 |
| 1.27 | vet `printf` 报告 `%w` 包装 `*E` 而 `E` 实现 error 的潜在 bug | 错误包装统一用值类型或 `errors.Join` |
| 1.27 | `go tool trace -http=:6060` 仅监听 localhost | 诊断端点显式绑定 |
| 1.27 | 要求 macOS 13+；`linux/ppc64` 改 ELFv2 | Docker 基线镜像不变 |
| 1.27 | `//line` 相对路径解析规则变化 | 不使用手写 line directive |

---

## 5. 本项目「吃满 1.27」的落地清单与验收

| # | 落地动作 | 位置 | 验收方式 |
|---|---|---|---|
| 1 | `go.mod` 声明 `go 1.27`，启用 `stdversion` vet 与 `tool` directives | `go.mod` | `go test ./...` 无 stdversion 告警 |
| 2 | 全项目统一 `encoding/json/v2`，外部不可信输入走 `jsontext` 宽松选项 | `internal/contract/json.go` | 兼容回放测试：重复键 / 非法 UTF-8 / Pydantic 输出样例 |
| 3 | ID 改用标准库 `uuid` UUIDv7 | `internal/contract/ids.go` | 单调性 + 唯一性测试 |
| 4 | 泛型方法、泛型类型别名、自引用约束、`new(expr)`、函数类型推断 | `internal/store/index.go`、`internal/matchbox/*.go`、`internal/llm/*.go` | 编译 + 单测 |
| 5 | `strings.Lines` / `FieldsSeq` 零分配逐行解析 | 发现层适配器、SSE | benchmark 对比 `strings.Split` |
| 6 | `errors.AsType` 替换 `errors.As` | 执行层失败分类 | 单测 |
| 7 | `sync.WaitGroup.Go` 替换 Add+go+Done | 并发发现/并发执行 | race 测试 |
| 8 | `testing/synctest` 虚拟时钟测超时/心跳/退避 | `internal/execution/*_test.go` | 无 `time.Sleep`，毫秒内完成 |
| 9 | `testing.B.Loop` + `T.Context` + `T.ArtifactDir` | benchmark / E2E | `go test -bench` / 产物落盘 |
| 10 | `os.Root` 限制配置目录，`weak`+`AddCleanup` 管缓存 | `internal/matchbox/store.go`、`internal/build/cache.go` | 符号链接逃逸测试 |
| 11 | `net.JoinHostPort` 替代 `%s:%d` | 传输层、探测 | vet hostport 零告警 |
| 12 | `URL.Clone` / `Values.Clone` 深拷贝 | 传输层 | 单测 |
| 13 | `strings.CutLast` / `bytes.CutLast` | 路径与 URL 后缀解析 | 单测 |
| 14 | `hash/maphash.Hasher` 统一去重键 | `internal/contract/ids.go` | 单测 |
| 15 | `runtime/trace.FlightRecorder` 常驻环形缓冲 | `internal/observability` | 异常落盘测试 |
| 16 | `/debug/pprof/goroutineleak` 端点 | `cmd/server` | 故意泄漏的 goroutine 能被报告 |
| 17 | `slog.NewMultiHandler`（JSON + GUI 内存日志） | `internal/observability` | 双写断言 |
| 18 | `default.pgo` PGO profile | 模块根 | `go build` 日志出现 `-pgo` |
| 19 | `GOAMD64=v3` 可选构建目标（默认 v1） | `Makefile` | `make build-v3` 成功 |
| 20 | 不手动设 `GOMAXPROCS`，保留容器感知 + 动态更新 | 全部 | `runtime.GOMAXPROCS(0)` 在容器内等于 cgroup 限额 |
| 21 | `CrossOriginProtection` + `Server.MaxHeaderValueCount` 加固 | `internal/httpserver` | 集成测试 |
| 22 | 统一 `io.ReadAll`（1.26 2× 优化） | 所有 HTTP 读取 | 代码审计 |
| 23 | `go fix -diff` 现代性检查进 CI | `.gitea/workflows/go-ci.yml` | CI 零 diff |
| 24 | `go test -race`（cgo 调用 1.26 起开销 -30%） | CI | 全绿 |

**不启用项及理由**：`GOEXPERIMENT=simd`（API 不稳定、需实验开关）、`runtime/secret`（仅 Linux amd64/arm64 且需实验开关，用显式 `clear()` 等价替代）、`crypto/mldsa` / `crypto/hpke`（业务不需要）、`GOAMD64=v3` 作为默认（破坏老 CPU 可移植性，改为可选目标）。这些不是「没吃到」，而是权衡后不引入不稳定/不可移植开关。

---

## 6. 一句话结论

1.24→1.27 **语法变化只有 6 项**（泛型类型别名、`new(expr)`、自引用泛型约束、泛型方法、struct literal key 放宽、函数类型推断泛化），全部默认启用且本机 1.27.3 已确认；**性能收益绝大多数是默认自动获得**（Green Tea GC -10~40%、cgo -30%、小对象分配 -30%、Swiss Table map、容器感知 GOMAXPROCS、json/v2 解码、io.ReadAll 2×、flate、HTTP/1 drain），真正需要「主动做」的只有：**显式 import `encoding/json/v2`、不手动设 GOMAXPROCS、生成 `default.pgo`、可选 `GOAMD64=v3`、以及把新 API 用进代码**。
