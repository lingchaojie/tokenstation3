## Why

Claude Code 在 Auto 模式下随 Messages 请求提交工具审核上下文。KIRO 直连转换丢失此协议，无法人工确认的会话会拒绝工具操作。已验证部分 KIRO OAuth 账号在 Q 和 KRS 均可使用原生 `permission-classifier`，另有账号在两端均拒绝该模型。

## What Changes

- KIRO 直连 Messages 识别显式的 `dangerous_tool_use` 请求，按最终工具 ID 返回真实审核结果，支持 SSE 和 JSON。
- 采用两阶段审核、受限证据和有界故障切换。模型不可用仅影响审核，不停用主推理账号。
- 汇总真实审核 Credits，按实际账号记录脱敏诊断。保持已有主模型定价与旧版独立分类请求行为。

## Capabilities

### New Capabilities
- `kiro-auto-mode-safeguards` 用 KIRO 原生权限分类器审核 Claude Code 的工具调用。

### Modified Capabilities

无。

## Impact

涉及 Go 后端的 KIRO 转换、网关调度、用量及测试。每个工具可能额外产生两阶段推理与等待。无需数据库迁移、管理面板更改或外部审核服务。此变更不包含上线操作。
