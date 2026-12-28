# tick-scheduler 面试备考文档：导航与学习指南

> 一句话：这套文档把 tick-scheduler（Go 实现的分布式定时任务调度系统）拆解成「能讲、能画、能指到代码和证据」的面试素材；目标不是背稿，而是被连环追问时不露馅。

**这套文档是什么**：共 11 篇专题文档加本篇导航，覆盖项目速览与简历口径、架构与核心流程、数据模型与正确性不变量、源码走读、高可用与故障演练、性能与可观测性、测试与交付、两篇面试问答、速查卡与白板演练、已知不足与演进设计。

**写给谁**：正在准备中国大厂后端 / 基础架构 / 云原生 / 数据库岗位面试、工程基础偏初级的求职者。所有技术术语首次出现给出英文原文和一句话解释；所有数字、行为、函数名都能在仓库里找到依据。

**怎么最高效地用**：

1. 先花 15 分钟读 [01 项目速览](01-project-overview.md) §2、§7，知道「一句话怎么讲」；再读 [02 架构设计](02-architecture.md) §1、§6，建立架构与主流程骨架。
2. 按下面 §2 选一条路线（3 天速成 / 7 天吃透 / 面试前 1 小时），每条路线都写明读什么、跳过什么、做什么练习、怎么自检。
3. 每篇文末的「自测清单」是验收标准：先合上文档口述，再点开折叠的参考答案；答不顺就回到对应章节，不要往后赶进度。
4. 面试当天只保留两份材料：本篇 §2.3 的 1 小时路线 + [10 面试速查卡与白板演练](10-cheatsheet-whiteboard.md)。

---

## 1. 文档地图

| 编号 | 文档 | 一句话讲什么 | 读完你能回答 |
|---|---|---|---|
| 01 | [项目速览、简历口径与介绍稿](01-project-overview.md) | 全貌、13 行项目拆解矩阵、简历写法、30 秒 / 2 分钟 / 10 分钟介绍稿与口径说明 | 用 1 句话 / 30 秒 / 2 分钟介绍项目；简历怎么写不翻车；实测数字与简历原始基线怎么区分；「上线过吗」怎么答 |
| 02 | [架构设计与核心流程](02-architecture.md) | 架构图、选主与任期、四个 Leader 循环、端到端时序、三个状态机、gRPC 协议与超时体系 | 画出架构图；说清一次任务从创建到终态每一步写哪张表、靠什么约束兜底；为什么是 at-least-once |
| 03 | [数据模型与正确性不变量](03-data-model-correctness.md) | 四张表与全部约束、并发竞态表、5 条关键 SQL 逐句走读、幂等与退避公式 | 每个约束在防哪个 bug；`fence_token` 为什么不是「比较大小」的栅栏；物化与回收为什么不会重复 |
| 04 | [核心代码走读](04-code-walkthrough.md) | 按依赖顺序走读全部源码包，附 7 道现场看代码题与 5 分钟演示调用链 | 说出任意文件 / 函数的职责与关键行号；给定代码指出竞态或 bug；面试官只给 5 分钟时演示哪条调用链 |
| 05 | [高可用机制与故障演练](05-high-availability-drills.md) | 选主 / 租约 / 回收 / 栅栏机制，4 类故障演练的时间线与证据，演练中发现的两个真实 bug 与一个配置教训 | 完整复述一个演练（注入 → 观测 → 断言 → 结论）；1.060s 接管怎么构成；`timeout_ms` 为什么要明显大于租约 TTL |
| 06 | [性能基线、可观测性与审计](06-performance-observability.md) | 物化压测口径与结果、23 个指标、12 条告警、4 个 Grafana Dashboard、9 种审计事件 | 2,076.69 exec/s 能代表什么、不能代表什么；出故障看哪些指标与告警；怎么用 `audit_events` 证明决策来自哪个实例 |
| 07 | [测试、CI/CD 与部署交付](07-engineering-delivery.md) | 19 个单测 + 10 个集成测试、本地复现、CI 4 个 job、Dockerfile 与 GHCR 发布、Kustomize / Argo CD | 为什么集成测试用真实 PostgreSQL / etcd；CI 门禁什么；`v0.1.1` 怎么发布；Argo CD 做到哪一步、没做什么 |
| 08 | [面试问答（上）：架构、分布式与系统设计](08-interview-qa-architecture.md) | 55 题：项目与简历、架构流程、选主与高可用、调度语义与正确性、故障演练、系统设计延伸（未实现） | 每个 P0 高频题的一句话回答 + 展开 + 追问；延伸设计题怎么讲清「未实现」的边界 |
| 09 | [面试问答（下）：数据库、Go 与工程细节](09-interview-qa-code-database.md) | 68 题：SQL 与 PostgreSQL、Go 并发、gRPC、etcd、可观测性、测试、行为面与现场题（手写 SQL、找 bug、容量估算） | 锁 / 事务 / 索引 / MVCC 怎么答；context 与 goroutine 模型；现场手写 SQL、Equal Jitter 与找竞态 |
| 10 | [面试速查卡与白板演练](10-cheatsheet-whiteboard.md) | 数字 / 状态 / SQL 速查、白板 6 步画法、28 条术语、30 条必背、10 个易被问倒的点、20 问快答、考前 60 分钟清单 | 考前 30–60 分钟快速回忆全部数字与图；按固定步骤在白板上画出四张图 |
| 11 | [已知不足、诚实边界与演进设计](11-limitations-evolution.md) | 已验证 vs 未验证范围表、边界大表、「不够生产级」四步应对、演进设计、3 个会改 + 3 个会保留、红线清单 | 「上线过吗 / 不够生产级怎么办」怎么答；哪些话不能说；水平扩展、多租户、事件驱动怎么演进 |

---

## 2. 推荐学习路线

### 2.1 3 天速成路线（每天约 2–2.5 小时，目标：能讲能画）

| 天 | 读什么（按顺序） | 跳过 / 略读 | 练习 | 自检方式 |
|---|---|---|---|---|
| 第 1 天（2.5h） | [01](01-project-overview.md) 全篇（重点 §2、§4、§6、§7、§9）→ [02](02-architecture.md) §1–§7 → [05](05-high-availability-drills.md) §1 → [10](10-cheatsheet-whiteboard.md) §1、§4 | 02 §8–§10 先略读；03 只看 §2 表格；04 / 06 / 07 / 09 先不读 | 白板默画 02 §1 架构图与 §6 时序图各 1 遍；用 01 §7 的 30 秒版和 2 分钟版各讲一次并计时 | 01 自测清单 Q1、Q6；02 文末自测任选 3 题 |
| 第 2 天（2.5h） | [03](03-data-model-correctness.md) §2、§4、§5、§7、§8 → [04](04-code-walkthrough.md) 开头「阅读路线」第一遍 7 个关键点 + 「面试官只给 5 分钟看代码」调用链 → [08](08-interview-qa-architecture.md) A–D 段的 P0 题只读「一句话回答」 | 04 §7–§19 第二遍精读、09 的 H 现场题、06 的压测细节 | 手写物化领取 SQL、Ack 与结果写入的栅栏条件、回收 CTE 的四个 CTE 名字；对着 [result.go:57](../internal/store/postgres/result.go) 讲清迟到结果为什么写不进去 | 03 自测清单任选 4 题；04 §21 题 1、题 4、题 6 |
| 第 3 天（2.5h） | [05](05-high-availability-drills.md) §2–§8 → [06](06-performance-observability.md) §1–§5、§7 → [07](07-engineering-delivery.md) §1、§5、§6、§7 → [11](11-limitations-evolution.md) 全篇 → [10](10-cheatsheet-whiteboard.md) §6、§7、§9 | 07 §4 本地复现与 §8 留到 7 天路线动手；04 第二遍不读 | 不看稿复述演练 01（注入 → 观测 → 断言 → 结论）；用 11 §3 的四步框架练一次「这不够生产级」的回应 | 05 自测清单任选 3 题；11 自测清单任选 3 题；本篇 §8.1 的 10 项至少勾上 8 项 |

### 2.2 7 天吃透路线（每天约 2–3 小时，含读代码、跑测试、起 compose、复述演练）

| 天 | 读与看 | 动手 | 复述与自检 |
|---|---|---|---|
| 第 1 天（2h） | [01](01-project-overview.md) 全篇 + [02](02-architecture.md) §1–§7 | 基于 01 §7 用「自己的话」重写 1 分钟稿；录 2 分钟音频回听 | 01 自测 Q1–Q2；能脱稿说 3 个硬核点（选主与任期、正确性下沉数据库、演练与基线） |
| 第 2 天（3h） | [02](02-architecture.md) §8–§11 + [03](03-data-model-correctness.md) 全篇 + [04](04-code-walkthrough.md) §1–§6 | 在纸上默写四条不变量 → 对应约束 → 对应 SQL，再对照 03 §2、§5 修改 | 02 文末自测；03 自测清单；能指到 [0001_init.up.sql](../internal/store/migrations/0001_init.up.sql) 的约束行 |
| 第 3 天（3h） | [04](04-code-walkthrough.md) 阅读路线「第二遍」第 1 次（§1–§6）+ §20；[07](07-engineering-delivery.md) §4.1 | 本机跑 `go test ./...`、`go vet ./...`；有 gcc 再跑 `go test -race ./...`（Windows 无 gcc 可跳过，说明 `-race` 由 Linux CI 验证） | 对照 04 §20 说出易读漏的细节与已修正的文档 / 注释出入（原问题 + 现行口径）；对着源码讲清选主与 `termCtx` 取消来源 |
| 第 4 天（3h） | [04](04-code-walkthrough.md) 第二遍第 2–3 次（§7–§19）+ §21 现场题；[07](07-engineering-delivery.md) §4.2 | 准备真实 PostgreSQL 与 etcd 后跑 `go test -tags=integration -count=1 ./...`（环境变量见 07 §4.2 与 README §6）；不跑压测，直接读 [local.json](../hack/bench/results/local.json) 即可 | 04 §21 题 1–7 至少能口述 4 题；说出 [result.go:57](../internal/store/postgres/result.go) 与 [reclaim.go:23](../internal/store/postgres/reclaim.go) 并发时谁赢 |
| 第 5 天（3h） | [05](05-high-availability-drills.md) 全篇 + [10](10-cheatsheet-whiteboard.md) §10 现场演示命令 + [README.md](../README.md) §3 | `docker compose -f deploy/compose/docker-compose.yml up --build -d` 起栈；创建 once 与 cron 任务（README 示例已是 `@every 5s`，也可用 5 段 `*/5 * * * *`；6 段含秒表达式会被拒绝）；查 `/v1/executions`、审计、Scheduler `/metrics`（18081 / 18082）与 Worker `/metrics`（19101 / 19102）；执行 [verify-invariants.sql](../hack/drills/verify-invariants.sql) 确认 4 项为 0；有余力重跑一个演练（例如 `01` 脚本，约 80s，脚本会 `compose down -v` 重置栈） | 复述演练 01 与 02 的完整时间线，不看稿说出 1.060s / 70ms / 6.546s / 7.076s |
| 第 6 天（3h） | [06](06-performance-observability.md) 全篇 + [07](07-engineering-delivery.md) 全篇 | 跑 `./scripts/ci/validate-dashboards.sh`；本机有 kustomize 时跑 `kustomize build deploy/kustomize/overlays/dev`，看 PreSync Hook 与 sync-wave 注解 | 用 06 §9 讲一次「Worker 被强杀」的指标排障故事；说出 CI 4 个 job 各门禁什么 |
| 第 7 天（3–4h） | [08](08-interview-qa-architecture.md) 的 26 道 P0 题 + [09](09-interview-qa-code-database.md) 的 31 道 P0 题（先自己口述再看「一句话回答」）+ [11](11-limitations-evolution.md) 全篇 + [10](10-cheatsheet-whiteboard.md) §1、§6、§7、§8 | 做一次全真模拟：2 分钟介绍 → 白板画架构与时序 → 抽 5 道 08 / 09 题 → 用 11 §3 应对一次「不够生产级」的质疑 | 本篇 §8.1 十项全部勾选；答不顺的题记下文档名，当天回补 |

### 2.3 面试前 1 小时路线

| 时间 | 做什么 | 自检方式 |
|---|---|---|
| 0–10 分钟 | [10](10-cheatsheet-whiteboard.md) §1 关键数字、§2 状态与枚举：只记「数值 + 口径 + 出处」 | 合上文档写出 6 个数字：2,076.69 exec/s、P99 5.23ms、1.060s、6.546s、8.313s、4/4 PASS |
| 10–25 分钟 | 10 §6 的 30 条必背（先只背 12 条 P0）+ §7 最容易被问倒的 10 个点 | 遮住右侧，逐条口述；卡住的记下题号 |
| 25–40 分钟 | [01](01-project-overview.md) §2 一句话 / 三句话版本 + §7 的 30 秒与 2 分钟介绍稿，朗读 2 遍并计时 | 无稿讲 2 分钟版，控制在 2 分 30 秒内 |
| 40–55 分钟 | [08](08-interview-qa-architecture.md) P0：Q1、Q8、Q16、Q24、Q27、Q36、Q40；[09](09-interview-qa-code-database.md) P0：A1、A2、A5、B1、C1、D1、H1，只读「一句话回答」 | 每题只看标题先说一遍，再看答案补漏 |
| 55–60 分钟 | 10 §9 面试前 60 分钟复习清单 + §10 现场演示命令；本篇 §8.1 十项快速过一遍 | 能说出「被问数字 → 打开哪个文件」 |

---

## 3. 如何使用每篇

### 3.1 统一结构

- **开篇定位**：多数文档以「读完这篇你能回答什么」或「一句话」开头，先看它决定要不要精读。
- **主体展开**：概念按「是什么 → 为什么这么设计 → 不这样会怎样 → 面试怎么答」组织；重要段落配可删减的真实代码片段（保留文件与行号）、mermaid 图和对比表。02 末尾有 ADR（Architecture Decision Record，架构决策记录）风格的决策表；04 有「第一遍 30 分钟」「面试官只给 5 分钟」等阅读路线。
- **问答篇（08 / 09）**：每题固定四段——「一句话回答」→「展开」→「追问与加分点」→「陷阱」；未实现的设计题明确标注「延伸设计（未实现）」。
- **工具篇（06 / 07）**：先讲指标 / 测试机制，再给数字、命令与「面试怎么答」口述稿。
- **速查篇（10）与边界篇（11）**：10 用来考前回忆，11 用来回答「上线过吗 / 不够生产级 / 重做会改什么」，并给出红线清单。
- **文末自测清单**：每篇都有 4–8 个问题，答案包在 `<details><summary>参考答案</summary>` 里。正确用法是先合上文档口述或写下答案，再展开对照。

### 3.2 建议的主动学习方法

1. **合书复述（费曼技巧）**：每读完一节关掉文档，用 3 句话讲给「不懂分布式的人」听；讲不顺的地方就是没读懂的地方，回原文重读。
2. **白板画图**：按 10 §4.0 的 8 个标题起步，再用 §4.1 架构 6 步、§4.2 时序 10 步、§4.3 Attempt 状态机、§4.4 ER 图各画一遍。目标：3 分钟内画完架构图、一次任务时序图、Attempt 状态机与四张表的 ER 图。
3. **对着源码讲**：打开 [result.go:57](../internal/store/postgres/result.go)、[dispatch.go:156](../internal/store/postgres/dispatch.go)、[reclaim.go:23](../internal/store/postgres/reclaim.go)、[materialize.go:38](../internal/store/postgres/materialize.go)，指着行号讲出条件和理由，不看文档；再按 04 「面试官只给 5 分钟看代码」的调用链完整演示一次。
4. **先答后看自测清单**：把自测当模拟面试，能说出「结论 + 代码位置 + 证据」三件套才算过，而不是「看着眼熟」。
5. **录音 / 找人模拟**：2 分钟介绍稿录音回听；让同学或同事拿 08 / 09 的标题随机抽题追问「为什么」，用 11 §3 的四步框架回应「这不够生产级」。
6. **数字只记口径与出处**：不要背孤立数字，每个数字都要能接一句「口径是什么、证据在哪个文件」。数字总表见 10 §1，压测口径见 06 §1.3，演练口径见 05 §2。

---

## 4. 项目拆解总览（精简版）

> 一行一个卖点：「设计是什么 → 代码在哪 → 拿什么证明 → 去哪篇看细节」。完整 13 行矩阵（含追问题）见 [01 §4](01-project-overview.md)。

| 简历卖点 | 设计要点 | 关键代码 | 验证证据 | 详见文档 |
|---|---|---|---|---|
| 多副本选主与任期控制 | etcd Session（默认 TTL 10s）+ Campaign；`sess.Done()` 或 Leader Key Watch 任一触发即 cancel 任期，`runTerm` 等四个循环全退后再退位 | [election.go:88](../internal/election/election.go)、[scheduler.go:61](../internal/scheduler/scheduler.go) | 演练 01：删 Leader Key 后 `scheduler-b` 1.060s 接管，旧 Leader `loop_running=0, leader=0` | [02](02-architecture.md)、[05](05-high-availability-drills.md)、[08](08-interview-qa-architecture.md) |
| 物化幂等与 SKIP LOCKED | 单事务 `FOR UPDATE SKIP LOCKED` 领到期 schedule，再 `UPDATE schedules` + `INSERT ... ON CONFLICT DO NOTHING`，底线是 `UNIQUE(schedule_id, scheduled_at)` | [materialize.go:38](../internal/store/postgres/materialize.go)、[0001_init.up.sql:54](../internal/store/migrations/0001_init.up.sql) | 50,000 条压测重复 0；`TestMaterializeConsistencyAndIdempotency` | [03](03-data-model-correctness.md)、[04](04-code-walkthrough.md)、[06](06-performance-observability.md) |
| `fence_token` 结果栅栏 | `attempts.fence_token` 是 IDENTITY 主键；Ack / 结果用 `WHERE fence_token=$1 AND status=...` 做等值 + 状态条件更新，命中 0 行即拒绝 | [0001_init.up.sql:66](../internal/store/migrations/0001_init.up.sql)、[dispatch.go:156](../internal/store/postgres/dispatch.go)、[result.go:57](../internal/store/postgres/result.go) | 演练 01 attempt 1→2（`fence_token` 1→2）；`TestApplyResultFencingAndBackoff` | [03](03-data-model-correctness.md)、[04](04-code-walkthrough.md)、[08](08-interview-qa-architecture.md)、[09](09-interview-qa-code-database.md) |
| 单条 CTE 回收 | 一条 SQL 四个 CTE（`expired → closed_attempts → decided → audited`）：区分 ack / exec 超时、SQL 内算退避、写 2 条审计 | [reclaim.go:23](../internal/store/postgres/reclaim.go) | 演练 01：`exec_deadline` 后 70ms（ACK 后 24.070s）回收；`TestReclaimCTE`、`TestReclaimExhaustedImmediately` | [03](03-data-model-correctness.md)、[05](05-high-availability-drills.md)、[09](09-interview-qa-code-database.md) |
| 创建幂等与 cron 回归 | `schedules_idem_key_uq` 去重；仅 once 把 key 透传到 execution，cron 每次触发独立 | [schedules.go:94](../internal/store/postgres/schedules.go)、[materialize.go:85](../internal/store/postgres/materialize.go)、[api.go:102](../internal/api/api.go) | 压测幂等重放 `idempotency_replay_executions=1`；回归测试 [store_test.go:162](../test/integration/store_test.go) | [03](03-data-model-correctness.md)、[04](04-code-walkthrough.md)、[05 §7.1](05-high-availability-drills.md) |
| Worker 租约注册与 compact 重同步 | Worker 以 5s 租约自注册；registry 先 Get 快照得 revision R，再 `WithRev(R)` Watch，compact 或断流时全量重同步 | [registrar.go:78](../internal/worker/registrar.go)、[registry.go:118](../internal/registry/registry.go) | 演练 02：kill 后 key 6.546s 过期、注册表 7.076s 降为 1，attempt 2 由 `worker-b` 成功；`TestRegistrySnapshotWatchAndCompactionResync` | [02](02-architecture.md)、[05](05-high-availability-drills.md)、[08](08-interview-qa-architecture.md) |
| gRPC 流式派发与 Equal Jitter 重试 | 服务端流 `Execute`：首帧 Ack、终帧 Result；Ack 写 `exec_deadline = ack_at + timeout_ms`；退避 `min(max_ms, base * 2^(n-1)) * (0.5 + rand * 0.5)` | [worker.proto:9](../api/proto/tick/v1/worker.proto)、[worker.go:140](../internal/worker/worker.go)、[dispatcher.go:178](../internal/dispatcher/dispatcher.go)、[backoff.go](../internal/backoff/backoff.go) | 演练 01 / 02 中流中断后由 `exec_timeout` 兜底并重试成功；`TestBaseDelay`、`TestEqualJitterBounds` | [02](02-architecture.md)、[03](03-data-model-correctness.md)、[09](09-interview-qa-code-database.md) |
| 4 类故障演练与不变量 SQL | 4 个脚本共用 `lib.sh` 与 `run-all.sh`：重置栈 → 注入故障 → 采集 SQL / 指标 / 日志 → 校验 4 项不变量全为 0 | [run-all.sh](../hack/drills/run-all.sh)、[verify-invariants.sql](../hack/drills/verify-invariants.sql) | 一次 `run-all` 4/4 PASS（80s / 41s / 37s / 57s）；4 个证据目录 | [05](05-high-availability-drills.md)、[10](10-cheatsheet-whiteboard.md) |
| 可观测性与审计 | 23 个 `tick_*` 指标、3 条记录规则 + 12 条告警、4 个 Dashboard 即代码、9 种 `audit_events` 带 `actor_id` | [metrics.go:66](../internal/observability/metrics.go)、[tick-scheduler.rules.yaml:4](../deploy/observability/prometheus/rules/tick-scheduler.rules.yaml)、[domain.go:51](../internal/domain/domain.go) | `validate-dashboards.sh` 输出 4 dashboards / 23 metrics；演练 01 审计 `actor_id` 区分 `scheduler-a` 与 `scheduler-b` | [06](06-performance-observability.md)、[09](09-interview-qa-code-database.md) |
| 测试、CI 与镜像交付 | 19 个单测 + 10 个集成测试（真实 PostgreSQL / etcd）；CI 4 个 job；tag 触发 Buildx 推 GHCR；Kustomize dev / prod + Argo CD PreSync Hook | [ci.yml:12](../.github/workflows/ci.yml)、[release.yml:35](../.github/workflows/release.yml)、[migration-job.yaml:8](../deploy/kustomize/base/migration-job.yaml)、[application.yaml:13](../deploy/argocd/application.yaml) | README 记录 `main` @ `3e83a6a` CI 4 个 job 全绿、`v0.1.1` release 成功（镜像 `:v0.1.1` / `:sha-3e83a6a` / `:latest`）；Argo CD 仅清单与渲染校验 | [07](07-engineering-delivery.md)、[11](11-limitations-evolution.md) |

---

## 5. 仓库证据索引

| 证据 | 路径 | 是什么 | 面试中怎么引用 |
|---|---|---|---|
| 项目说明与实测汇总 | [README.md](../README.md) | 使用说明、API 与配置默认值、§6 测试与物化基线、§7 演练结果、§8 可观测性、§9 CI / 发布已验证记录、§11 已知边界 | 先用它的实测汇总讲「结论与数字」，再用 §10 定位到源码；[README.md:5](../README.md) 已链接到本导航；其旧版 6 段 cron 示例、状态拼写与演练 03 表述已于 2026-12-28 修正，原问题与现行口径见 §7 第 4 条 |
| 设计骨架与实现对照 | [SKELETON.md](../SKELETON.md) | 简历条目 → 骨架设计 → §16「骨架假设 vs 实际实现」对照表 | 讲「设计稿和最终实现的差异」时引用；不要引用已被 §16 和代码推翻的早期假设（如 testcontainers-go、golang-migrate） |
| 物化压测原始结果 | [hack/bench/results/local.json](../hack/bench/results/local.json) | 50,000 条 / 4 materializer / batch 200 / 24.0767812s / 2076.6895 exec/s / P99 5.2312ms / `duplicate_groups: 0` / 幂等重放 1 | 被问「数字哪来的」时给出该文件；仓库只提交了 `local.json`（`latest.json` 被 `.gitignore` 忽略）；强调只覆盖物化路径 |
| 演练总览 | [run-all summary](../hack/drills/evidence/run-all-20261228T074331Z/summary.md) | 2026-12-28T07:47:06Z 的一次完整 `run-all`：4/4 PASS，80s / 41s / 37s / 57s | 开场证明「四类故障都实际跑过且全过」，再按演练号指向对应证据目录 |
| 演练 01 证据 | [01 summary](../hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/summary.md)（同目录有 `timeline.log`、`metrics_*.prom`、`sql_*.txt`、`api_audit_final.json`） | 1.060s 接管、旧 Leader 归零、attempt 1 在 `exec_deadline` 后 70ms 回收、attempt 2 成功、`actor_id` 区分前后实例 | 讲高可用时逐条指 `timeline.log` 与 `sql_audit_events.txt`；区分「ACK 后 24.070s」与「`exec_deadline` 后 70ms」两个口径 |
| 演练 02 / 03 / 04 证据 | [02](../hack/drills/evidence/02-worker-kill/20261228T074452Z/summary.md)、[03](../hack/drills/evidence/03-etcd-raft-leader-failure/20261228T074533Z/summary.md)、[04](../hack/drills/evidence/04-postgres-primary-switchover/20261228T074610Z/summary.md) | 02：key 6.546s 过期、注册表 7.076s 降为 1；03：新 Raft Leader 2.096s（term 2→3）、2.719s 控制面检查通过；04：切换 8.313s、10.131s 恢复产出 | 每个演练只讲「注入了什么 → 观测到什么 → 怎么断言」；03 不要引用历史证据 `summary.md` 里「0 -> 1 acquisitions」那一行（旧脚本误算，历史记录不改写；README.md:255、SKELETON.md:763 已更正，脚本已修复，详见 05 §5） |
| CI 与发布配置 | [.github/workflows/ci.yml](../.github/workflows/ci.yml)、[release.yml](../.github/workflows/release.yml) | CI 4 个 job（unit / race / integration / manifests）；tag 触发 Buildx 推送 GHCR | 讲门禁时直接打开 `ci.yml` 指 job 名与命令；run ID、digest 属于 README「已验证记录」，仓库内无法离线复核，要说明出处 |
| 部署与运维资产 | [deploy/](../deploy/)（compose、kustomize base + overlays、observability、argocd）、[scripts/ci/](../scripts/ci/) | 本地演练栈、K8s 清单与 PreSync Hook / sync-wave、Prometheus 规则、4 个 Grafana Dashboard 与校验脚本 | 讲「配置即代码」时可演示 `validate-dashboards.sh` 与 `kustomize build` 输出；主动说明 Argo CD 未在真实集群部署 |
| 测试与压测代码 | [test/integration/](../test/integration/)、[test/bench/materialize/](../test/bench/materialize/)、[registry_integration_test.go](../internal/registry/registry_integration_test.go) | 19 个单测 + 10 个集成测试（真实 PostgreSQL + etcd）与物化压测工具 | 被问「你怎么证明」时说出具体测试函数名与断言，而不是「测了很多」 |

**引用证据的三件套**：先说结论或数字 → 说明口径（测了什么、没测什么、在什么环境） → 给出文件路径与行号或证据目录。例如：「删 Leader Key 后 `scheduler-b` 1.060s 接管，这是本机 Docker Compose 演练，证据在 `hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/summary.md` 与 `timeline.log`」。不要只背 digest、run ID 或孤立数字。

---

## 6. 术语表（核心 20 条，完整 28 条见 10 §5）

| 术语 | 一句话解释 |
|---|---|
| Scheduler（调度器） | 多副本控制面：任一实例提供 HTTP API；仅 Leader 在任期内运行物化、派发、回收与注册表维护四个循环。 |
| Worker（执行器） | 多副本执行面：以 5s 租约自注册到 etcd，经 gRPC 服务端流接任务、执行 HTTP 回调并回传结果。 |
| Leader（领导者） | 当前持有 etcd 选主租约与 Leader Key 的 Scheduler 实例。 |
| Term（任期） | 一次当选到失去租约或辞职的区间，绑定 `termCtx`；取消后四个循环全部退出才重新参选。 |
| Lease（租约） | etcd 中带 TTL 的会话：选主默认 10s，Worker 注册默认 5s。 |
| Materialize（物化） | 把到期 schedule 变成一条 `pending` execution，并推进 `next_run_at`。 |
| Dispatch（派发） | 为 `pending` execution 认领并创建 attempt（生成 `fence_token`），再经 gRPC 流推给选中的 Worker。 |
| Execution（执行实例） | schedule 在某个 `scheduled_at` 的一次触发，可经历多次 attempt。 |
| Attempt（尝试） | 一次派发给某个 Worker 的执行尝试，主键是 `fence_token`。 |
| Reclaim（回收） | 把超过 `ack_deadline` 或 `exec_deadline` 的活跃 attempt 关闭，并决定重试或终态。 |
| fence_token（尝试栅栏令牌） | `attempts` 的 IDENTITY 主键，唯一标识一次 attempt；Ack / 结果用 `WHERE fence_token=$1 AND status=...` 条件更新，不是比较大小的经典 fencing token。 |
| Idempotency-Key（幂等键） | 创建接口的请求头或 body 幂等键，由唯一索引去重；只有 once 任务透传到 execution，cron 每次触发独立。 |
| At-least-once（至少一次尝试） | 已落库的 execution 在 `max_attempts` 内至少被尝试一次；超时或失败可能重复回调，预算耗尽后终态 `failed`。 |
| Partial Unique Index（部分唯一索引） | 只对满足 `WHERE` 条件的行生效的唯一索引，如 `attempts_one_active_uq` 保证同一 execution 至多一个活跃 attempt。 |
| SKIP LOCKED | PostgreSQL 行锁子句：跳过已被其他事务锁住的行，让多个并发循环各自领取不冲突的行。 |
| CTE（Common Table Expression，公用表表达式） | `WITH ... AS (...)` 子句；回收用单条 CTE 在一个事务里完成分类、关闭、决策与审计。 |
| Equal Jitter（等抖动） | 指数退避乘 `0.5 + rand * 0.5`，结果落在 `[base/2, base)`，避免重试在同一时刻集中爆发。 |
| Rendezvous Hashing（最高随机权重哈希） | 对 `executionID:workerID` 取哈希最大者来选择 Worker，Worker 增删时尽量少迁移。 |
| Watch / Revision / Compact | etcd 的监听 / 全局版本号 / 历史压缩；registry 从快照 revision R 起 Watch，compact 或断流时全量重同步。 |
| Misfire（漏触发） | cron 应触发时刻已过却未物化；本项目默认 skip，不补跑。 |

---

## 7. 口径约定与注意事项

1. **事实优先级**：源码、测试、演练证据、CI 配置 > [README.md](../README.md) > [SKELETON.md](../SKELETON.md)。发现文档与代码矛盾，以代码和证据为准；2026-12-28 已把 README / SKELETON / 注释里的出入修正（清单与原问题见 §7 第 4 条），面试可按「原问题 + 现行口径」主动说明。
2. **数字口径（2026-12-28 仓库实测与已验证记录）**：
   - 物化基线：50,000 条到期 schedule（once / cron 各半）、4 materializer × batch 200、24.08s、2,076.69 exec/s、P99 5.23ms、重复 0（[local.json](../hack/bench/results/local.json)）。它只覆盖物化路径（plan + UPDATE + INSERT），不含派发、回调、结果落库，不能叫「系统吞吐」。
   - 故障演练：4/4 PASS（80s / 41s / 37s / 57s）；演练 01 接管 1.060s、回收在 `exec_deadline` 后 70ms（ACK 后 24.070s）；演练 02 key 6.546s 过期、注册表 7.076s 降为 1；演练 03 新 Raft Leader 2.096s（term 2→3）、控制面 2.719s 检查通过、Scheduler 未切主；演练 04 切换 8.313s、10.131s 恢复产出。
   - 规模类：23 个指标（18 Scheduler + 5 Worker）、12 条告警、3 条记录规则、4 个 Dashboard、9 种审计事件、29 个测试（19 单测 + 10 集成）、CI 4 个 job。
   - 简历原始基线数字不在本套其他文档正文出现，只保留在 [01 §9.1](01-project-overview.md) 的「口径说明」里作对比；其他场景一律使用上一条的实测口径。
3. **不夸大、只讲能指认证据的内容**：
   - 系统是 **at-least-once（至少一次尝试）**，不是 exactly-once；回调副作用要靠业务幂等去重。
   - 4/4 演练是本机 Docker Compose 演练栈，不是生产集群；Argo CD 只有清单与渲染校验，未在真实 K8s 集群部署；API 未做鉴权；未实现 `resume`、分页游标、按错误类型差异化退避；`-race` 只在 Linux CI 验证。
   - 没做过的压测（派发、回调、回收）不要说有数字；延伸设计题一律标注「未实现」。
4. **已修正的文档 / 注释出入（原问题 + 现行口径）**（除标注「保留口径提醒 / 非本次修正项」者外均为 2026-12-28 同步修正；面试仍以代码和证据为准）：
   - 旧版 README §3 的 6 段 cron 示例 `*/5 * * * * *` 写错，已修正：[README.md:100](../README.md) 改为 `@every 5s`，[README.md:120](../README.md) 与 :155 写明只支持标准 5 段或 `@every` / `@hourly` 等描述符、不支持含秒 6 段（见 01 §10.1、04）。
   - 旧版 README §7 把演练 03 写成「Scheduler 选主任期切换 1 次（0→1）」，已更正为「Scheduler 未发生选主切换」（[README.md:255](../README.md)、[SKELETON.md:763](../SKELETON.md)）；`metrics_*` 与日志显示 `scheduler-b` 全程 leader；`0 -> 1` 是旧脚本只统计单实例前值的误算，`hack/drills/03-etcd-raft-leader-failure.sh:150` 已修复为同时汇总两侧前值，历史证据 `summary.md` 仍保留旧脚本输出（历史记录不改写，见 05 §5）。
   - 旧版 [registry.go](../internal/registry/registry.go) 包注释与行内注释写 `Watch(rev+1)`，已修正为 `WithRev(R)`（[registry.go:1-4](../internal/registry/registry.go)、[registry.go:121](../internal/registry/registry.go) 与 [registry_integration_test.go:26](../internal/registry/registry_integration_test.go)）；代码一直是 `WithRev(rev)`（[registry.go:118](../internal/registry/registry.go)）；start_revision 是包含式的，从 R 起 Watch 可能重放一次 R 的事件，PUT / DELETE 幂等所以重放无害。
   - 旧版 README §4 把 schedule 状态写成 `cancelled`，已修正为 `canceled`（[README.md:140](../README.md)）；代码常量与 CHECK 约束是 `canceled`（[domain.go:20](../internal/domain/domain.go)）。
   - `:latest` 镜像 tag 未在 [release.yml](../.github/workflows/release.yml) 显式声明，依赖 `docker/metadata-action` 的默认行为（详见 07 §6；保留口径提醒，非本次修正项）。
   - 旧版 README §6 写「~17–18ms 取消任期」，仓库无对应证据，已改为「删除 Leader Key 后旧任期 context 被取消、另一实例在 3s 内接管」（[README.md:215](../README.md)）；测试只断言 `< 3s` / `< 4s`（实测只 `t.Logf`）；要报数字就用演练 01 的 1.060s。
   - 设计稿早期假设（testcontainers-go、golang-migrate、`reclaim.sql`、`TestRegistryCompactionResync`、`test/fault/`）均已被实现推翻，其中 [SKELETON.md:702](../SKELETON.md) 与 [SKELETON.md:705](../SKELETON.md) 已同步为实际测试名 `TestRegistrySnapshotWatchAndCompactionResync` 与 `reclaim.go`；SKELETON 指标表的 `loop_running`「四循环」也已同步为三循环（[SKELETON.md:483](../SKELETON.md)，`runTerm` 仍等四个循环全退）；演练 02 的 `timeout_ms=6000` 只是历史教训，当前脚本与证据是 10000。
   - 其他已于 2026-12-28 同步的注释 / 清单出入：`attempt_duration_seconds` 旧 Help「Execution duration from ACK to finish」已改为回调耗时 `Result.DurationMs`（[metrics.go:109](../internal/observability/metrics.go)，实际 Observe 的是 Worker 上报的回调耗时，不含 Ack 前等待）；[secret.yaml:12](../deploy/kustomize/base/secret.yaml) 已由单主机占位改为多主机 + `target_session_attrs=read-write&connect_timeout=3` 占位（仍是 `CHANGE_ME` 占位命名、未在真实集群验证，生产必须替换）；[README.md:321](../README.md) 的 Worker 重试措辞已改为只派给「注册表快照里仍存在」的 Worker（不保证进程一定存活）。
   - 同一轮还修正了：`SKELETON.md:342` 伪代码的 `WithRev(R + 1)`（`从 R+1 开始`）→ `WithRev(R)`（从 R 开始，R 的事件可能重放一次，PUT/DELETE 幂等）；README 目录树（[README.md:75](../README.md)）的 `hack/bench/` 路径笔误 → `bench/results/`（压测源码在 `test/bench/materialize`）；集成测试示例 export（[README.md:210-211](../README.md)）的 `55432` → compose 主库端口 `55433`，并注明 compose 未映射 etcd、需另起本地 etcd（`52379` 或自行映射 2379）。
   - 简历与设计稿写 2026.06–2026.08 分里程碑，但仓库全部提交、实测与证据都在 2026-12-28；面试时说「按里程碑规划，最终一次性落地并留下可复现证据」，不要编逐月进度（口径说明，非修正项）。
5. **版本基准**：本文档基于 2026-12-28 的仓库状态（基线提交 `dbf8e8d` + 随后提交的 2026-12-28 同步修正）。如果之后仓库有更新（配置默认值、测试数、指标、演练数字等），以仓库最新源码、测试与证据为准，并同步检查受影响章节。
6. **红线表述**：不能说的完整清单和替代说法见 [11 §6](11-limitations-evolution.md)；拿不准时宁可说「仓库里没有验证过」，也不要补一个听起来合理的数字。

---

## 8. 自测：我准备好面试了吗

### 8.1 10 项检查清单

- [ ] 我能用 1 句话、30 秒、2 分钟三个版本介绍项目，2 分钟版不超时，且没有「exactly-once」「已上生产」之类说法（01 §2、§7）。
- [ ] 我能在 3 分钟内在白板上画出架构图、一次任务时序图、Attempt 状态机和四张表的 ER 图（10 §4）。
- [ ] 我能不看文档说清系统是 at-least-once 而不是 exactly-once，并说出至少 3 个会导致重复回调的场景（08 Q24、05 §8.4）。
- [ ] 我能说出四条数据库不变量分别由哪个约束或写法保证，并指到迁移 SQL 的行号（03 §2、[0001_init.up.sql](../internal/store/migrations/0001_init.up.sql)）。
- [ ] 我能讲清 `fence_token` 为什么是「等值 + 状态条件更新」而不是比较大小，以及它挡不住外部 HTTP 副作用（08 Q27、03 §5.5）。
- [ ] 我能从「删 Leader Key」讲到接管、回收、重试成功与 `actor_id` 变化，并报出 1.060s / 70ms / 24.070s（05 §3）。
- [ ] 我能解释 2,076.69 exec/s 与 P99 5.23ms 的口径边界，不把它说成整个系统的吞吐（06 §1.5、§2）。
- [ ] 我能在 5 分钟内按调用链对着源码演示选主退出、认领派发、结果栅栏、单条 CTE 回收（04「面试官只给 5 分钟看代码」）。
- [ ] 我能诚实回答「上线过吗 / 不够生产级 / 是不是 AI 写的 / 你贡献了什么」，并给出可执行的补齐路线（11 §2–§3、08 Q55）。
- [ ] 我用本篇 §2.3 的 1 小时路线做过一次完整自测，答不上的题都回到了对应文档补过（10 §9）。

### 8.2 自测清单

**Q1. 这套文档的事实优先级是什么？发现 README 与代码矛盾时怎么办？**

<details><summary>参考答案</summary>

源码、测试、演练证据、CI 配置 > README.md > SKELETON.md。数字统一使用 2026-12-28 的实测与已验证记录。遇到矛盾以代码和证据为准；README / SKELETON / 注释里的旧出入已于 2026-12-28 修正，面试可按「原问题 + 现行口径」主动说明：旧版 README 的 6 段 cron 示例已改为 `@every 5s`（只支持 5 段与 `@every` 等描述符）；演练 03 历史证据 `summary.md` 的「0→1 acquisitions」是旧脚本误算，实际未发生 Scheduler 切主（历史记录不改写，README / SKELETON 与脚本已修正）；旧 `registry.go` 注释的 `Watch(rev+1)` 已改为 `WithRev(R)`（R 起 Watch 可能重放一次，PUT / DELETE 幂等无害）；状态值一直是 `canceled`（旧版 README 曾误拼 `cancelled`，已改）。
</details>

**Q2. 3 天速成路线和 7 天吃透路线最大的差别是什么？只有 3 天时最应该跳过什么？**

<details><summary>参考答案</summary>

3 天路线只求「能讲能画」：读 01 / 02 / 03 / 05 / 06 / 07 / 11 的主干与 10 的速查，自检靠口述和文末自测。7 天路线在此之上加入 04 的完整两遍代码走读、跑单元 / 集成测试、起 compose 栈验证 API / 指标 / 不变量 SQL、重跑演练与模拟面试。只有 3 天时跳过 04 第二遍（§7–§19），09 只读 P0 的一句话回答，06 / 07 不做动手复现（但第 5–7 天仍建议至少起一次 compose 栈）。
</details>

**Q3. 面试前 1 小时为什么要先看 10 和 01 的介绍稿，而不是从头重读 08 / 09？**

<details><summary>参考答案</summary>

1 小时是唤醒记忆而不是学新知识。顺序是：10 §1 数字、§6 必背、§7 十个坑 → 01 §2 / §7 的介绍稿（最先被问、最能定调）→ 08 / 09 只抽 P0 题读「一句话回答」→ 10 §9 清单。08 加 09 共 123 题，重读根本读不完，P0 清单（08 共 26 题、09 共 31 题）才是最高频的部分；而且介绍稿讲不顺，后面的细节题会失去上下文。
</details>

**Q4. 被问「2,076.69 exec/s 是怎么测的、能代表系统吞吐吗」，怎么答？**

<details><summary>参考答案</summary>

这是 2026-12-28 本机 Docker Desktop / WSL2、16 逻辑核上的物化基线：压测工具直接造 50,000 条到期 schedule（once 到期与 cron 逾期各半），4 个 materializer、batch 200，24.08s 完成，2,076.69 exec/s，单条物化 P99 5.23ms，重复组 0，幂等重放返回同一 schedule 且未新增 execution（[local.json](../hack/bench/results/local.json)）。它只覆盖物化（plan + UPDATE schedules + INSERT executions），不含派发、gRPC、Worker 回调、结果落库，也不含事务提交与锁等待；P99 是 Prometheus 直方图桶的线性插值。派发与回调路径没有压测，所以只能叫「物化基线」，不能外推成系统吞吐。
</details>

**Q5. 面试中想展示证据，按什么顺序引用？**

<details><summary>参考答案</summary>

三件套：结论或数字 → 口径（测了什么、环境与限制）→ 证据路径（文件、目录或行号）。例如讲演练 01：「删 Leader Key 后 `scheduler-b` 1.060s 接管，旧 Leader 四个循环全停；这是本机 compose 三节点 etcd 演练，证据在 `hack/drills/evidence/01-scheduler-leader-failover/20261228T074332Z/` 的 `summary.md`、`timeline.log` 与 `sql_audit_events.txt`。」不要只背 run ID 或 digest，也不要只说「我做过」。
</details>

**Q6. 哪些话绝对不能说？至少说出 5 条并给出替代说法。**

<details><summary>参考答案</summary>

①「系统保证 exactly-once」→ 是 at-least-once 尝试，副作用靠下游按业务键幂等；②「已上生产 / 在真实 K8s 集群运行」→ 本机 compose 演练栈 + CI 与 GHCR 镜像发布，Argo CD 只有清单与渲染校验；③「支持 6 段含秒 cron」→ 只支持 5 段 cron 与 `@every` 等描述符；④「2,076.69 exec/s 是系统吞吐」→ 只是物化路径基线；⑤「演练 03 中 Scheduler 重新选主」→ 实际只换了 Raft Leader，Scheduler 未切主；⑥「重试一定避开死 Worker」→ 重试只会派给「注册表快照里仍存在」的 Worker（不保证进程存活），`timeout_ms` 应明显大于 Worker 租约 TTL。完整红线清单见 11 §6。
</details>
