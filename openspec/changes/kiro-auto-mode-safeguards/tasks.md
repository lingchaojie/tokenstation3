# KIRO Auto 模式审核实施计划

目标与范围见 [设计](design.md) 和 [协议规格](specs/kiro-auto-mode-safeguards/spec.md)。沿用 Go、现有 AWS EventStream 解析器和网关调度器，不引入新依赖。以下路径均相对 backend/internal。

## 1. 输出协议
- [x] 1.1 在 pkg/kiro 新增普通文本、多个工具、结构化工具、终态截断的回归测试，验证缺少审核结果的失败。
- [x] 1.2 在 translator.go 增加可选审核回调，用最终工具 ID 和参数交付顶层 JSON 或最后一个 SSE delta 的审核结果。验证原始 Credits 与新增 Credits 只合并一次。

## 2. 分类器请求
- [x] 2.1 在 service/kiro_classifier_test.go 覆盖 Q/KRS、无效模型、超时、错模型、缺终态与计量，使用原生事件夹具。
- [x] 2.2 在 service/kiro_classifier.go 实现固定模型的单次内部请求，复用项目鉴权、代理、指纹及限流检查，拒绝异常结果并限制响应体。
- [x] 2.3 在 service/kiro_classifier_pool.go 验证并实现同组候选过滤、并发槽释放、审核专用退避和有界切换，隔离主推理及黏性会话。

## 3. 逐工具审核
- [x] 3.1 在 service/kiro_safeguards_test.go 复现 v1 上下文、畸形输入、工具 ID 冲突、证据超限、拒绝及弃权。
- [x] 3.2 在 service/kiro_safeguards.go 校验上下文、裁剪证据、严格解析两阶段结论，验证安全和不可用路径。
- [x] 3.3 在 service/kiro_runtime.go 只接入直连 Messages，核对原生搜索和共享入口边界、断连取消及主请求用量。

## 4. 联合验证
- [x] 4.1 用模拟上游覆盖主模型到审核再到 JSON/SSE 的全链路、切号、计量、零工具和无审核请求。
- [x] 4.2 运行 Go 回归、静态检查、OpenSpec 严格校验与变更审阅，记录验证结果与限制。
