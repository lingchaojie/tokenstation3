# KIRO Auto 模式审核验证

## 范围

使用本地模拟 HTTP 上游和 AWS EventStream 帧验证网关，未部署，也未再次调用正式服。前期探测确认 Q 和 KRS 都有可用账号，也有账号在两个端点均不支持该模型。实现不假设所有账号可用。离线测试的数据仅用于验证合并与计量，不能作为线上延迟或单次成本的预测。

## 验证路径

- `TestKiroSafeguardsMessages` 覆盖 JSON 和 SSE 的普通请求、纯文本、直接通过与复审拒绝。校验审核只出现在最终预期位置，主推理不接收审核规则，也不会把内部 Credits 字段交付客户端。
- `TestToolReview*` 核对工具 ID、还原名称、大整数参数、结构化输出及完整原生终态。新增用例复现了缺省输入被补成空对象、终止字段冲突时错误进入审核的问题。
- `TestCallKiroClassifier*` 使用 Q、KRS 请求夹具校验原生载荷、代理、身份和 profile ARN。拒绝错模型、截断、异常工具调用、冲突文本、缺失原生终态与超限响应。
- `TestKiroClassifierPool*` 与 `TestKiroSafeguardsFallback` 校验主请求只运行一次，审核专用退避、分组与模型别名限制、账号状态、代理、并发槽释放和 RPM。渠道别名用例在修复前复现了不符合原路由的备选被选中。
- `TestKiroSafeguardsPolicy`、`TestKiroSafeguardsCancellation` 和 `TestKiroSafeguardsMultipleToolsAndCaptureIsolation` 覆盖分阶段判定、无效输入、证据限制、取消、逐工具隔离及归档隔离。

## 限制

分类器是 KIRO 的内部模型。账号支持、返回格式、真实延迟及策略准确度可能变化。故障只影响审核，无法确定安全时不返回通过。纯服务端搜索、KIRO 中转、其他 API 和旧版独立审核请求沿用原有处理。未使用实际 Claude Code 客户端做上线后的端到端验收。

## 自动检查

以下 Go 命令在 `backend` 目录执行。

- `go test -race -p 1 -tags=unit -vet=off -count=1 ./internal/pkg/kiro ./internal/service -run 'Test(.*Kiro(Safeguard|Classifier)|ToolReview)'` 通过。覆盖协议和服务层新增的审核路径。
- `go test -p 1 ./...` 通过，62 个含测试的包全部成功。
- `go test -p 1 -tags=unit -timeout=20m ./internal/service ./internal/pkg/kiro ./internal/handler` 通过。3 个受影响的包均运行了整包测试。
- `go vet -p 1 ./internal/handler ./internal/pkg/kiro ./internal/service` 通过。

检查返回值处理后，重新运行 `go test -p 1 -tags=unit ./internal/pkg/kiro ./internal/service -run 'Test(.*Kiro(Safeguard|Classifier)|ToolReview)' -count=1` 和 `go test -race ./internal/pkg/kiro -count=1`，均通过。

使用与项目 Go 1.27 兼容的 golangci-lint 2.14.0，通过 `--new-from-patch` 检查包含全部新增文件的后端差异，结果为 0 issues。补丁与工作区比对一致。仓库根目录执行 `openspec validate kiro-auto-mode-safeguards --strict` 和 `git diff --check` 均通过。
