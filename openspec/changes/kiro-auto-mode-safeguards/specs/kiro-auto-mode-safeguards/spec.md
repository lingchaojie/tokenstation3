## ADDED Requirements

### Requirement: 请求范围与协议校验
网关 SHALL 仅为直连 KIRO Messages 请求中的显式 dangerous_tool_use 审核生成结果。

#### Scenario: 普通请求保持原行为
- **WHEN** 请求不含目标审核、走 KIRO 中转或走其他供应商
- **THEN** 不创建附加审核调用，不改写原有返回协议

#### Scenario: 上下文无效
- **WHEN** 上下文版本未知、规则缺失或审核项重复
- **THEN** 版本未知返回 unsupported，结构错误返回 unavailable，不产生安全结论或额外模型调用

### Requirement: 交付真实的逐工具决定
网关 SHALL 使用最终可见的工具 ID、名称、完整参数及受限的会话证据，调用 KIRO permission-classifier。

#### Scenario: 无需人工确认的安全工具
- **WHEN** 第一阶段严格返回 SAFE
- **THEN** 对应 ID 的结果为 evaluated 和 not_flagged，仅执行一次审核

#### Scenario: 高风险与不确定操作
- **WHEN** 第一阶段返回 UNSAFE 或 ABSTAIN
- **THEN** 进入解释与复审阶段，确定的不安全决定返回 flagged，最终弃权、非预期格式或缺少完整响应返回 unavailable

#### Scenario: 审核超时或缺少完整证据
- **WHEN** 提交的操作过大、ID 冲突、响应截断、取消或超时
- **THEN** 不为未完成的操作返回放行决定，不重放主请求

### Requirement: 保持 Anthropic 响应契约
网关 SHALL 仅在完成消息时写入一次审核结果，不修改客户端原有工具 ID。

#### Scenario: 流式工具调用
- **WHEN** 流式回复交付多个工具块
- **THEN** 工具块仍逐个发送，最后的 message_delta 在 delta.safeguard_results 中按 ID 返回决定，随后仅发送一次 message_stop

#### Scenario: 非流式回复
- **WHEN** 非流式回复包含工具调用
- **THEN** 顶层 safeguard_results 返回与流式相同的审核结构

#### Scenario: 没有客户端工具
- **WHEN** 有效审核请求结束但没有客户端 tool_use
- **THEN** 结果为 available，tool_uses 为空对象，不调用审核模型

### Requirement: 独立的审核失败处理与用量
审核 SHALL 优先使用主账号，在受限时间内只从授权的同分组 KIRO 直连账号中选择备选，并将真实计量合并一次。

#### Scenario: 分类器能力差异
- **WHEN** 主账号不支持 permission-classifier
- **THEN** 仅短期缓存该审核能力不可用，可切换符合条件的账号，不改变主模型健康状态、会话绑定或其账号归属

#### Scenario: 有效决定不会触发故障切换
- **WHEN** 审核产生明确拒绝或畸形决定
- **THEN** 不为获得不同结论切换账号，候选并发槽在所有退出路径释放

#### Scenario: 汇总审核消耗
- **WHEN** 主请求和若干审核尝试返回 Credits
- **THEN** 汇总已知 Credits，记录脱敏审核明细，不伪造缺失的计量，不增收主模型 token 费用
