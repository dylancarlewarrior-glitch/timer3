# OpenBar V4 本地历史行情（候选开发分支）

不覆盖用户的 V3，不合并 timer3 主分支。此目录为基于用户上传 V3 的增量开发，不是已验收发布版本。

## 源码重建
1. 从 OpenBar 官方 v0.12.14 标签恢复基础源码（commit d6b416a9c4ab5a92bf9a1e5448faec6b075a46be）。
2. 解码 base/v3-delta.patch.gz.b64（Base64 / gzip），应用 git apply --unidiff-zero。SHA256: 249d742f8165c14d378b20a94a63cb83fdf46967f5545e6dec514a041de87ec3。
3. 解码 v4-delta.patch.gz.b64，以同样方式应用 V4 补丁。SHA256: 1f3d9e013ec1bd41aadea82d201280b2cccfe8efda5bce99d76d096a6edab770。
4. 在 work 中执行 go get modernc.org/sqlite@v1.34.5、go mod tidy、go vet ./...、go test -count=1 ./...。
5. OPENBAR_HISTORY_LIVE=1 go test -count=1 -v -run '^TestHistoryActual2020$' ./market。
6. 工作流 .github/workflows/openbar-v4-build.yml 管理 Windows 构建与自动化验收证据。较早 overlay 目录是第一轮数据库实验，不是最新集成代码。

## 功能与边界
- 底部「本地行情」进入管理窗口；输入 ETHUSDT.P、BTCUSDT.P 或其他 Binance USD-M 永续品种。起始日期留空时请求上市时间；按 UTC 输入日期。
- 月包 SHA256 校验后事务入库，日包及 REST 补缺；取消后重新运行同一范围从已提交档案继续。数据库保存在独立 OpenBarV4 配置目录，可指定数据库文件路径，重启生效。
- 1m 为源数据，常用周期按 UTC 完整聚合。数据库拒绝把缺口伪装成完整 K 线。图表读取有界窗口，回放内部时间截止控制；保留已有模拟账户；不修改 Pine 引擎。
- 「仅本地行情」适用于已缓存的 Binance USD-M K 线。其他交易所、现货、非常用自定义周期不在本期缓存范围内；辅助行情信息仍可能请求网络。
- 区间回测使用当前 Pine 策略，和图表窗口独立，单次最多 300000 根；不是无限历史流式 Pine VM。资金费率独立存储，当前 Pine 回测不自动扣除资金费，结果明确标注。
- 自动化验收不能替代用户实际 Windows 桌面操作验收；未通过验收不标记正式版。
