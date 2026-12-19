# 多币种账本审计与接入要点

基线为 `bfd158d`。本轮覆盖 Go 库、PostgreSQL 存储、HTTP 与事件投递、React SDK，以及两个可运行的消费示例。沿用现有的双重记账、currency、科目、预留和冲正模型，无需迁移数据库。

## 接入 AI credits 与活动积分

同一用户使用同一 `account_holder`。每个独立计量的单位注册一个 currency，按 UID 传给读写接口。示例将 `CREDITS` 的 `Exponent` 设为 6，将 `POINTS` 设为 0。它们共用 `main_wallet` 科目，金额按各自的最小单位校验，分别对账。

| 业务动作 | 接入方式 | 必须保留的约束 |
| --- | --- | --- |
| 活动发放 | 用 `points_issue` 模板借记用户钱包，贷记系统发行科目 | 每次奖励有稳定的业务事件 ID，重试复用原键。键中区分业务、币种和事件，避免跨活动碰撞 |
| AI 计费 | 按 `CREDITS` 预留预算，再用 `Capture` 按实际用量扣款 | 每次增量有独立幂等键。取消时释放未用额度，超额或过期后停止扣款并交给业务方处理 |
| 钱包余额 | 按 holder 和 currency UID 读 `GetBalanceBreakdown` 的 `Available` | 余额展示与写入之间仍可能有并发请求，最终以预留结果为准。趋势总额含其他科目，不能作为消费限额 |
| 退款 | 关联原始凭证做整笔或部分冲正 | 重试保留原始凭证、原因、分数和键。等额多次退款各用独立的部分冲正键 |
| 运营对账 | 每个币种独立核对分录借贷、可用额、预留与事件回执 | 完整对账同时检查 `overall_passed` 和 `full_coverage`。Webhook 接收方按事件 UID 去重 |

如果赠送额度和购买额度有不同的过期、退款或抵扣顺序，宿主需要记录批次及来源。报价、活动资格、批次到期和迟到用量处理见[宿主职责](../../gaps/deposit-credits.md)。这里未改动 AZEx 应用。

## 复现与修复

| 场景 | 复现结果和修复 | 回归入口 |
| --- | --- | --- |
| 预留并发 | 100 分在固定事务快照中可被两次预留 80。余额加锁写入现在拒绝旧快照，宿主写事务使用 `READ COMMITTED` | `TestStaleTransactionCannotOverReservePoints` |
| 多币种隔离 | 重复传 holder 会成倍累计批量余额。查询先去重。100 分预留 80 后只剩 20 分，980 credits 保持不变，同键换币种返回冲突 | `TestPointsAndCreditsRemainIndependent` |
| 订单与回调 | 无期限记录被清扫、微秒精度重试冲突、并发插入中止调用方事务。排除无期限值，用冲突后读取处理并发并保存不同回调键的回执 | `TestBookingStore_CreateExpiryAndConcurrentReplay` 及 `TestBookingStore_Transition_IdempotencyKey_SurvivesForwardProgress` |
| 退款 | 已签名退款的重试会再次计算应退金额。先验证冲正链和原请求，符合条件时返回原凭证 | `postgres/reversal_signing_pin_test.go` |
| 历史余额 | 多科目造成重复日期，稀疏快照会漏掉未变化的科目。晚写的快照也可能把实际 150 显示成 100。按科目从期初和保留的分录重算，再按 UTC 日汇总 | `TestBalanceTrends_CurrencyTotalAcrossClassifications` 及 `postgres/snapshot_staleness_test.go` |
| 当日余额 | checkpoint 为 250 时，未汇总的 5 会被漏掉。历史报表现在合并增量并覆盖只有 checkpoint 的科目，快照按 UTC 读写 | `TestSnapshotExtraStore_MergeWithLive_SplicesTodayFromCheckpoint` |
| HTTP 与投递 | 校验秒数再转时长，拒绝大小写不同且值冲突的键，保留到期时间小数秒。投递失败进入重试后成功数仍为零 | `server` 与 `service/delivery` 中的请求和投递测试 |
| SDK | 遍历全部预留页，净额为零的空页仍可继续翻页。SSR 预取与客户端共用完整筛选条件和页大小 | `web/packages/ledger-react/test` |

## 验证与边界

在隔离的 PostgreSQL 测试库中运行下列用例，业务示例用 `ledger_app` 执行。两个示例分别演示[多币种模板](../../../examples/configured-ledger/README.md)和[用量扣款](../../../examples/credits-topup/README.md)。

```sh
go test -race -count=1 ./examples/configured-ledger ./examples/credits-topup
go test -race -count=1 ./postgres -run 'BookingStore|BalanceTrends|Snapshot|Revers|BalanceRead'
make build vet lint sqlc-diff test-submodules test-consumer
make test
cd web
npm ci
npm run -w @azex/ledger-react codegen:check
npm run -w @azex/ledger-react build
npm run -w @azex/ledger-react typecheck
npm run -w @azex/ledger-react test
```

Go 1.26.12 与 1.27.5 均通过示例验证。外部宿主需自行升级和重新构建，参考 [Go 补丁发布记录](https://go.dev/doc/devel/release)。历史报表按可见分录重算，归档前需要保存期初余额与审计窗口的分录。真实对象存储的保留策略、链上执行和生产流量下的容量需要在对应环境单独验证。
