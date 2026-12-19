# 平台行情运维

需求 §5.11、§7.3、§11.8；实现见 `internal/marketdata`（market-data-service，HTTP 8090、运维 9090，schema `market`）、撮合引擎的深度导出（`internal/matching/application/depth.go`）与网关的 WebSocket 公共频道（`internal/gateway/wsmarket.go`）。契约 `api/openapi/market.yaml`、`api/proto/exchange/market/v1`。

## 数据流

```text
matching-engine ──market.depth.internal（每 100 ms 变化的订单簿前 200 档，每 10 s 全量）──> market-data-service
币安盘口与成交（depth@100ms/500ms、aggTrade）────────────────────────────────────────> market-data-service
market-data-service ──market.depth（公共盘口：快照 + 增量，1 秒心跳）──┬─> api-gateway（depth: 频道）
                    ──market.trades（公共成交）─────────────────────┤  └─> market-maker（HOUSE 的参考簿，见 market-maker.md）
                                                                   └─> api-gateway（trades: 频道）
trade.events ──> market-data-service ──market.candle.events（CandleUpdated/Closed、TickerUpdated，每 500 ms）──> api-gateway（candles:、ticker: 频道）
trade.events ──> api-gateway（fills 私有频道）；order.events ──> api-gateway（orders 私有频道）
derivatives-engine ──derivatives.market.depth.internal / derivatives.trade.events──> 同上（合约的公共盘口在 derivatives.market.depth；合约的 fills 由 derivatives-service 推）
参考行情（币安）──> market-data-service ──每秒：MarkPriceUpdated、IndexPriceUpdated、FundingRateUpdated──> api-gateway（mark-price:、funding: 频道）
                                       └─标记价 10 秒算不出──> risk.events（SystemDegraded）
```

- 公共盘口与成交由 market-data-service 统一发布（ADR-0015）：显示参考市场的交易对发币安的盘口与成交（见下文「参考盘口与成交」），其余交易对转发引擎自己的深度（`*.depth.internal`）与平台成交。
- 深度与成交主题都是派生状态：从内存直接发，不走 outbox，丢一份由下一份补上；只保留 1 小时，没有 retry/dlq，不进 ClickHouse。市场服务、网关与 market-maker 都从主题末尾读（`kafka.Tail`，不提交位移），启动后最多 10 秒拿到全部订单簿。
- `market.candle.events` 同样由市场服务直接发布，也不进 ClickHouse。平盘分钟（见下文「规则」）另经 outbox 发到业务主题 `market.candle.flats`（保留 7 天，有 retry/dlq），analytics 把它写进 `candles_1m`。
- 市场服务的消费组 `market-data` 读 `trade.events`：按交易对的 sequence 幂等（已应用的跳过），一批成交在一个事务里写 K 线、最近成交和进度；写库失败则内存状态作废，重新从库加载后重投。库里的数据都能从 `trade.events` 重建。

## 规则

- K 线周期 `1m 3m 5m 15m 30m 1h 2h 4h 6h 12h 1d 1w 1M`，UTC 对齐，周从周一开始。只存有成交的区间；查询时无成交区间用上一根收盘价补平（成交量 0），第一笔成交之前的区间不返回。
- **平盘分钟**（协调会话 2026-10-04 代用户决定：ASTRA 的 1 分钟 K 线断续；审查 AU 后改为由成交触发）：对不跟随参考市场的交易对与合约（instrument 列表里没有 `reference_symbol` 的交易对，及指数交易对如此的合约；测试服即 ASTRA-USDT 与 ASTRA-USDT-PERP；列表还没读到时一个也不算），在开关 `market.flat_minutes` 对它打开时（按交易对，默认关；名单每 10 秒重新判定一次，启动时先判定再读成交；启动后 instrument 列表一次都没读到时成交先不处理、整批重试，直到读到为止——否则这段积压里的空分钟永远不会入库，审查 AV），**下一笔成交被应用时**把它与上一根 1m K 线之间没有成交的分钟存成平盘 K 线：开高低收都是上一根收盘价，成交量与笔数 0（指标 `market_flat_minutes_total`）。更长的周期把它当作一笔量为 0、价格为上一收盘价的成交：以平盘分钟开头的 5m/15m… 开盘价就是上一收盘价，高低价算上它，与 ClickHouse `candles()` 由 1m 汇总的结果一致。平盘分钟与揭示它的成交在同一事务里写库，并经 outbox 发 `CandleClosed` 到 `market.candle.flats`，analytics 把它写进 `candles_1m`（`updated_at` 取分钟开始）。只看成交、不看时钟：同一交易对的成交按 sequence 到达，一分钟只有在后面的成交到了之后才确定没有成交，所以成交消费者落后多久（部署重启、崩溃、Redpanda 演练）都得到同样的 K 线，迟到的成交进它自己的分钟，不会并进平盘 K 线，WebSocket、REST 与 ClickHouse 一致。最后一笔成交之后的分钟在下一笔成交到来前不入库：WebSocket 照常推一根进行中的平盘 K 线（区间开始时一次 `CandleUpdated`），REST 查询照常补平，ClickHouse 暂缺（平台币每 45～60 秒内必有一笔成交，见 [market-sim.md](market-sim.md)）。平盘分钟不单独推送（它入库时已被同一批里成交的 K 线取代为当前 K 线）。只向前生效：一笔成交最多往前补 1 小时（`FlatCatchUp`），更早的空档不入库（查询照旧补平）；从没成交过的品种没有。例外只有引擎主备切换时的时钟偏差：sequence 在后、时间戳却落在上一分钟的成交在这里计入当前 K 线（K 线不重开），在 ClickHouse 计入它自己的分钟（那一分钟若已是平盘，由成交算出的行覆盖它）。
- 当前 K 线变化时每 500 ms 推 `CandleUpdated`；区间结束时推一次 `CandleClosed`，新区间在有成交前推一根平盘 K 线。ticker 变化时推 `TickerUpdated`，没变化也每 15 秒重推一次（`TickerHeartbeat`）：网关从 `market.candle.events` 的末尾读，没有参考市场替它推送的冷清交易对（如 ASTRA-USDT）否则要等下一笔成交才出现在 `tickers` 频道里。
- 24 小时 ticker 按分钟计算：窗口是当前分钟加前 1439 分钟；`open` 是窗口前最后一笔成交价（之前没有成交时取窗口内第一笔），`change = (last − open) / open`（小数，8 位）；窗口内没有成交时 `last` 沿用上一笔、成交量 0；从未成交的交易对价格为 null。
- 下单价格带与市价保护价的锚点（顺序见 [trading.md](trading.md)，审查 B150）：跟随参考市场的交易对先取内网参考价 `GET /internal/market/{symbol}/reference`（币安价，价格事件期间是叠加后的价），没有才用交易服务自己 `fills` 里的最后一笔成交价；不跟随的交易对（平台币）先取 5 分钟内的最新成交价，没有时才用这个参考价，再没有用最后一笔成交价，不论多旧（缓存 1 秒）。不跟随参考市场的交易对（平台币 ASTRA-USDT）的"参考价"是平台自己的市场（`source: platform`）：与它的永续指数同一算法的价格（见下文"指数价"），没有时盘口中价（买一、卖一各值 100 以上），再没有时 market-sim 30 秒内上报的目标价（`source: simulation`）；market-sim 每 5 秒经 `PUT /internal/market/{symbol}/simulated-price`（`{"price": "…"}`，204；只接受已上市、不跟随参考市场的交易对，否则 409 `MARKET_NOT_SIMULATED`）上报，这也是它的心跳：开关 `sim.halt_on_loss` 打开时，1 分钟没有心跳的交易对与它的永续由本服务置 `HALT`，记在 `market.sim_halts`，心跳恢复 30 秒后放开（`SimGuard`，见 [market-sim.md](market-sim.md#心跳与停牌设计-9a5)）。这样交易对很久没有成交、盘口又空时，价格带不会锁在一笔旧成交上（ASTRA 设计 §4，见 [market-sim.md](market-sim.md#价格带不锁死市场设计-4)）。参考行情（币安公开数据，仅测试环境）见下文，HOUSE 虚拟流动性见 [market-maker.md](market-maker.md)；端到端脚本 `marketdata.sh` 在不跟随参考市场的 ETH-BTC 上成交。

## 数据保留（M1）

用户 2026-10-10 决定 Postgres 只留半个月。服务自己每小时清理的窗口都更短，保持不动：`trades` 7 天、参考 K 线（不含价格事件叠加的）7 天、合约数据每周期 501 个周期长度且最多 15 天（原 30 天）、爆仓 1 天。`exchangectl retention run [--dry-run] [--days 15]`（编码会话的工具，运维锁下跑，首轮人工、之后每日定时）按库调用各服务的 `Retention`，本服务的是 `internal/marketdata/adapters/postgres/retention.go`，每批 5,000 行、各自短事务：

| 表 | 删除条件（cutoff = 现在 − 15 天） |
|---|---|
| `candles` | 平台 K 线 1m–12h，**收盘**（开盘时间 + 周期长度）不晚于 cutoff——按收盘算，长周期的当期 K 线开盘可能早已超过 15 天；条件先限开盘时间不晚于 cutoff，批删走迁移 market 00011 的 `candles_intraday_open`（审查 LI ②） |
| `funding_periods` | 已结算、资金费时刻早于 cutoff（未结算的当期累计留着） |
| `reference_candles` | 开盘早于 cutoff，价格事件叠加的也删（服务自己只删不叠加的） |
| `trades`、`futures_stats`、`futures_liquidations` | 早于 cutoff（兜底：服务自己的清理停了也不超过 15 天） |

不删：平台 K 线 1d/1w/1M（协调会话 2026-10-10 19:0x 决定永久保留：只有平台交易的交易对的长周期图要它们，一天一行），`symbols`（各交易对的 `last_sequence` 是成交去重的依据：成交按 sequence 不超过它就跳过，删掉成交与 K 线不会让重投的旧成交重算），`feed_halts`、`sim_halts`、`sim_heartbeats`。没有对账依赖这些表。

## 接口

REST（经网关，无需登录，`Cache-Control: public, max-age=1`）：

| 路径 | 内容 |
|---|---|
| `GET /v1/market/tickers` | 所有上架交易对的 ticker（带 `rank`，基础资产的市值排名） |
| `GET /v1/market/summary?limit=` | 首页概览：TRADING 状态、以 USDT 计价、有价格的交易对的涨幅榜、跌幅榜、成交额榜（各 `limit` 条，默认 5，最多 20） |
| `GET /v1/market/sparklines?symbols=A,B&range=7d\|24h` | 行情列表的走势，一次最多 60 个交易对（阶段 4 B7）：取图表同源（参考市场或平台自己）的最近 168 根 1 小时 K 线收盘价，`7d` 均匀抽成 56 个点、`24h` 取最后 24 个；每个交易对的收盘价缓存 5 分钟，取不到的交易对不出现在结果里。两个用户站 10 ms 内要的行合成一个请求 |
| `GET /v1/market/{symbol}/ticker` | 一个交易对的 ticker；未上架或已下线 404 |
| `GET /v1/market/{symbol}/depth?limit=` | 深度 `[价格, 数量]`，最多 200 档，带公共盘口的 sequence；显示参考市场时是币安的盘口 |
| `GET /v1/market/{symbol}/trades?limit=` | 最近成交（最多 100 条，新的在前），带交易对内编号 `trade_number`；显示参考市场时是币安的成交 |
| `GET /v1/market/{symbol}/candles?interval=&from=&to=&limit=` | K 线（最多 1000 根，时间 RFC 3339）；返回 `to` 之前开盘的最近 `limit` 根。向前翻页：把已拿到的最早一根的 `open_time` 作为 `to`，正好再拿 `limit` 根、不重叠 |

WebSocket `wss://astras.vip/v1/ws`：

- 公共频道无需 `auth`：`ticker:{symbol}`、`depth:{symbol}`、`trades:{symbol}`、`candles:{symbol}:{interval}`（交易对与合约），合约另有 `mark-price:{symbol}`、`funding:{symbol}`（见下节）与 `liquidations:{symbol}`（币安在该合约上的爆仓单，见「合约数据」一节）。消息 `{"channel": ..., "type": ..., "data": ...}`；订阅 ticker、K 线时先收到最近一条。
- `tickers`：一个订阅拿到全部交易对与合约的 ticker（行情列表、首页、跑马灯用，只占 50 个订阅名额中的 1 个）。订阅后先收 `{"channel":"tickers","type":"snapshot","data":[...全部 ticker，按代码排序]}`，之后网关每秒把这一秒内变化过的交易对合成一条 `{"type":"update","data":[...]}` 发出（每个交易对只带最新一条）；没有变化就不发。
- 深度：订阅后先收 `{"type":"snapshot","seq":n,"data":{"bids":[...],"asks":[...]}}`，之后是 `{"type":"update","seq":n+1,"prev_seq":n,"data":{变化的档位}}`，数量 `"0"` 表示该档消失。`seq` 是本网关实例的计数，`prev_seq` 对不上就重新订阅；每 30 秒重发一次快照。网关按 `market.depth` 消息的 `prev_sequence` 应用增量，接不上的增量丢掉、等下一个快照（最多 10 秒）。
- 私有频道（需 `auth`，带每用户 `seq`，可用 `last_seq` 补发）新增 `orders`（订单状态变化：NEW、OPEN、PARTIALLY_FILLED、FILLED、CANCELED、REJECTED 及成交累计）与 `fills`（每笔成交的一方：角色、价格、数量、手续费）。

## 查看

```bash
ssh exchange 'curl -s localhost:9090/metrics' | grep -E '^market_|kafka_consumer_lag'   # 或经容器 wget
```

- 指标：`market_updates_published_total`、`market_update_publish_failures_total`、`market_public_messages_total{kind,source}`（公共盘口与成交消息，`source` 为 `reference` 或 `platform`）、`matching_depth_published_total`、`matching_depth_publish_failures_total`、`kafka_consumer_lag{group="market-data"}`、`ws_pushed_total{channel}`（公共频道按类型计：ticker、depth、trades、candles）；参考盘口的指标见下文。
- 日志：`market state loaded`（启动加载的交易对数）、`market update push failed`、`depth export failed`（下一次会补上）。
- 数据：`SELECT * FROM market.symbols;`（每个交易对已应用到的 sequence 与最新价）、`SELECT interval, count(*) FROM market.candles GROUP BY 1;`。

## 合约：指数价、标记价与资金费率

需求 §11.7，实施计划 §7.3 任务 3；实现见 `internal/marketdata/domain/perpetual.go`（公式）与 `application/marks.go`（每秒一轮）。

- 合约（如 `BTC-USDT-PERP`）的 K 线、ticker、最近成交与深度和交易对一样：平台自己的来自合约分片 derivatives-engine 的 `derivatives.trade.events` 与 `derivatives.market.depth`（见 [matching.md](matching.md#分片现货与合约)），有参考市场的显示它自己的币安永续（见下文「参考行情」），同在上面的接口里，`/v1/market/tickers` 也包含合约。行情服务读 instrument-service 的全部合约（`margin_type=ALL`，审查 EK 的 C36）：币本位合约同样有标记价、资金费周期、参考盘口、K 线与 ticker；两站在 G4 之前只按自己的（线性）合约列表取用。`PREPARE` 的合约不进 `/v1/market/tickers` 与 `tickers` 频道（C37），但按名字取的 `/v1/market/{symbol}/ticker`、盘口、K 线、标记价照常回答（上架前核对用；ET ④）。
- 每秒对每个未下线的合约：
  - **指数价**：`index_symbol`（如 `BTC-USDT`）各价源的最新现货价（参考行情，5 秒内的才算；冷门交易对没有成交时币安不推送，它的最新价在带来它的那条连接 5 秒内还收到过任何消息时仍算新鲜——与盘口按连接判断同理，`market_reference_age_seconds` 也按此计；连接重建后旧价不算，新连接用 REST ticker 的最新价接上。G1c 上架后 88 个合约因此来回降级，2026-10-07 修。这样沿用最多 5 分钟（`QuietMax`，审查 FD C43）：超过的价格按它自己的年龄算，连接再活也不管用，免得某个币的流单独停了还一直沿用旧价；为此每分钟把这条连接 1 分钟内没带来过价格的币用一次 REST ticker 确认（一次请求，日志 `quiet reference prices not confirmed` 表示失败），只是没有成交的币因此一直在 5 分钟以内；确认与流里的价格在同一把锁内比较，请求发出之后流带来的更新的价格不会被覆盖。现货的确认按交易对列表请求，列表里有一个币安已下架的币（400，-1121）就整批失败——那时改取全部现货 ticker（权重 80）再挑出要的（审查 GB C53），ticker 里没有的币在 5 分钟后照常陈旧，每次连接只告警一次 `reference symbol missing from the tickers`。币安暂停交易（`BREAK`）的币 ticker 照样返回、最新价不再变：它的旧价会被一直确认为新鲜，这时要在 instrument 里把交易对与合约暂停（`exchangectl instruments pair-status … --to HALT`），不靠这里判断）按权重取中位数（两边权重正好各半时取两价平均），剔除偏离中位数超过 3% 的源后再取一次，8 位小数。可用源少于 `INDEX_MIN_SOURCES`（默认 2）时本轮没有指数价。平台自己的现货成交不算独立价源。价源权重 `INDEX_SOURCE_WEIGHTS`（如 `binance=1`，未列出为 1，0 表示停用）。**测试服只有币安一个源，配置为 1**；上线前按 §11.9 接入至少 3 个有授权的源。指数交易对不跟随参考市场时（平台币 ASTRA-USDT，ASTRA 设计 §5.2 与 A4 审查后的澄清；须是已读到的交易对列表里没有 `reference_symbol` 的交易对，列表还没读到时一律当作跟随，绝不改用平台盘口）唯一的价源是平台自己的市场（`platform`，一个源就够，不受 `INDEX_MIN_SOURCES` 限制），不用裸中价：取最近 60 秒的时间加权成交价（每个成交价按它作为最新价的时长加权，窗口开头沿用窗口前最后一笔），盘口中价只在买一、卖一各值 100（计价币）以上且距最近成交不超过 1% 时才与它平均；60 秒内没有成交时，合格的中价单独顶上（最近成交须在 5 分钟内），都没有时本轮没有指数价，10 秒后合约降级为只减仓；跟随参考市场的指数交易对从不改用平台盘口（那是 HOUSE 对参考盘口的复制）。
  - **标记价**：`index × (1 + basis)`，`basis` 是合约盘口中间价相对指数的偏离 `(mid − index) / index` 的 30 秒 EMA（每秒一个样本，α = 2/31，保留 12 位小数），盘口缺一边时样本为 0；`basis` 限制在 ±1% 以内，8 位小数。服务启动时 EMA 从 0 开始（标记价等于指数价）。
  - **溢价指数样本**：按合约的冲击名义金额（`impact_notional`，测试服 10000 USDT）在盘口两边算平均成交价（冲击买价、冲击卖价），`premium = (max(0, 冲击买价 − index) − max(0, index − 冲击卖价)) / index`；深度不够冲击名义金额的一边记 0。
  - **预估资金费率**：本周期样本平均值 `P`，`rate = clamp(P + clamp(interest − P, ±0.05%), ±funding_cap)`，8 位小数；正值多头付空头。
- 资金费周期按合约的 `funding_interval_hours`（8 小时即 00:00、08:00、16:00 UTC）。样本累计在 `market.funding_periods` 里（每分钟保存一次，重启最多丢一分钟的样本）；周期结束后的第一次有标记价的计算把该周期**结算**：写入费率、平均溢价、利率、当时的标记价与指数价（`settled_at`），并发 `FundingRateUpdated{final=true}`。服务停机跨过结算点时，恢复后的第一轮补结算，用恢复时的标记价；整个周期都不在线则该周期没有记录，不收资金费。derivatives-service 按已结算的记录收付资金费（任务 6）。
- **降级**：一个合约连续 10 秒算不出标记价（价源不足），发 `risk.events` 的 `SystemDegraded{reason=INDEX_SOURCES}`（键为合约代码），合约交易进入只减仓，由人解除，或合约服务在标记价连续新鲜满 `AUTO_RESUME_AFTER` 后自己解除（见 derivatives.md「只减仓（降级）」）；标记价恢复后发 `SystemRecovered`（仅通知）。不足 10 秒的断档（参考源重连）不降级，期间标记价停在最后一次的值。关掉开关 `market.reference_feed` 会让全部合约降级。
- 只能跑一个实例：周期样本在内存里累计，两个实例会重复采样。

接口与推送：

| 路径 / 频道 | 内容 |
|---|---|
| `GET /v1/market/{symbol}/mark-price` | 标记价、指数价（最后一次计算的值，从未算出时为 null）、预估资金费率、利率、下次结算时间、`degraded`、`updated_at` |
| `GET /v1/market/{symbol}/funding-rates?from=&to=&limit=` | 已结算的资金费率（新的在前，最多 1000 条）：结算时间、费率、标记价、指数价、平均溢价、利率、样本数 |
| `GET /internal/market/{symbol}/mark`（不经网关） | 以上加 `basis`、本周期平均溢价与样本数、各价源的价格、权重与是否采用（审计用；价源名称不对客户端公开，§11.9） |
| `mark-price:{symbol}` | 每秒一次：`mark_price`、`index_price`、`funding_rate`（预估）、`next_funding_time` |
| `funding:{symbol}` | `type=estimate`：预估费率变化时推送（不变时每 10 秒重推一次），新订阅者先收到最近一条；`type=settled`：周期结算时推一次，带结算标记价 |

Kafka：`market.candle.events` 上的 `MarkPriceUpdated`、`FundingRateUpdated`（键为合约）与 `IndexPriceUpdated`（键为指数的现货代码，带各价源）；都不进 ClickHouse，结算记录以 `market.funding_periods` 为准。

```bash
curl -s https://astras.vip/v1/market/BTC-USDT-PERP/mark-price | jq
ssh exchange 'sudo docker exec exchange-market-data-service-1 wget -qO- localhost:8090/internal/market/BTC-USDT-PERP/mark' | jq
```

```sql
-- 进行中的周期与最近的结算（PostgreSQL，schema market）
SELECT symbol, funding_time, samples, premium_sum / nullif(samples, 0) AS avg_premium FROM market.funding_periods WHERE settled_at IS NULL;
SELECT symbol, funding_time, funding_rate, mark_price, samples FROM market.funding_periods WHERE settled_at IS NOT NULL ORDER BY funding_time DESC LIMIT 10;
```

指标：`market_mark_age_seconds{symbol}`（-1 表示从未算出）、`market_index_sources{symbol}`（最近一次指数价用到的源数）、`market_contract_degraded{symbol}`、`market_funding_settled_total{source}`（结算费率的来源，见下节）；告警 `ContractDegraded`、`ContractIndexSourceMissing`。

### 标记价跟随币安（`market.reference_mark`，币本位设计 §3.1）

实现见 `application/markfeed.go`（订阅与取结算费率）、`application/marks.go`（选用与回退）、`adapters/binance/marks.go`。

- **订阅**：`market.reference_feed` 开着时，有 `reference_symbol` 的合约（测试服自 G1c 起 107 个：87 个 U 本位、20 个币本位；平台币的两个永续没有）订阅自己的币安永续的 `<symbol>@markPrice@1s`：U 本位走 `fstream` 的 `/market/stream`，币本位（`margin_type` COIN，如 `BTCUSD_PERP`）走 `dstream`，每条连接最多 200 个合约，跟随的合约变了就重连，断线退避重连（1 秒起，最长 30 秒）。取标记价 `p`、指数价 `i`、本周期预估资金费率 `r` 与下次结算时间 `T`。不论开关是否打开都订阅，用来观察两种标记价的差距。
- **跟随**：开关 `market.reference_mark` 按合约打开后，该合约每秒发布的标记价、指数价与预估资金费率是币安的（`MarkPriceUpdated` 照旧每秒一条），强平、ADL 与资金费都以它为准。自算（上面的指数、basis EMA、溢价样本）每秒照跑，作为后备，周期样本照常保存；`IndexPriceUpdated`（键为现货指数代码）仍是自算的现货指数。
- **回退**：币安的标记价超过 `MARK_SOURCE_STALE_SECONDS`（默认 10）秒没有更新，自算的价格顶上，**不进入只减仓**；指标 `market_mark_source_degraded{symbol}` 为 1，告警 `MarkPriceSourceDegraded`，日志 `reference mark price stale`；恢复后要连续 5 秒都在推送才切回——这期间每秒检查时最新一条不超过 2 秒（审查 EL C37 的迟滞与 ET ①：流时断时续时不来回切，来一条又停的不算；那时自算价格也没有就立即切回），日志 `reference mark price back`。服务启动后的前 10 秒（流还在连接）不算陈旧。两者都没有时，才按上面的规则在 10 秒后降级为只减仓。
- **资金费**：周期结束时间与币安的 `T` 相同时，预估费率跟随币安；周期结束后向币安 REST `fundingRate` 取该期已结算的费率与结算标记价（U 本位一次请求取全部合约，满一页 1000 条时改为逐个；币本位逐个；每 10 秒一次），最多等 2 分钟，期间该周期不结算；仍没有就用流里该期最后的预估费率（日志与指标记 `BINANCE_ESTIMATE`），再没有就用自算费率（`PLATFORM`）。币安结束周期的时间与我们不同（例如币安把该合约改成 4 小时）的周期不跟随费率，日志 `the reference market ends the funding period at another time`，此时应改合约的 `funding_interval_hours`（`gen-contracts.go` 按币安的 fundingInfo 写周期、利率与上限，重跑并部署即可，见 [instruments.md](instruments.md)）。结算日志 `funding period settled` 带 `source`（`BINANCE`、`BINANCE_ESTIMATE`、`PLATFORM`）。币安的费率（预估与结算）超过合约的 `funding_cap` 时按上限截断（日志 `past the contract's cap: capped`）；币安的结算标记价与本合约当时的标记价相差超过 5% 时不用它，用本合约的（日志 `a mark price far from the contract's`，审查 EM）。
- **打开时机**：打开开关的那一刻，标记价从自算跳到币安的（通常相差万分之几，`market_mark_reference_gap{symbol}` 实时显示自算相对币安的偏差），临界仓位可能因此被强平。按合约逐个在差距小、行情平稳时打开：`scripts/ops/house.sh follow-marks [N] [MAX_GAP]` 把正在交易、跟随币安却仍自算的合约加进开关的合约名单（开关的名单是整份设置的，脚本读出原有的再并上，设置前再读一次，免得冲掉这期间别人加的（重读到设置之间仍隔一次 jq 和一次 ssh 加 docker exec，约 0.5–1.5 秒，不是比较交换；那几秒里有人改名单仍会被覆盖，审查 B145）；开关从没设置过就从空名单开始，读出错就退出，不会只剩新加的；自己持运维锁，`DRY_RUN=1` 只列出会加哪些、不改，审查 B142），加 N 个（不带 N 全加），每个都要在相隔 5 秒的三次读数里差距都不超过 `MAX_GAP`（默认 0.001，即千分之一）、币安的标记价都不超过 2 秒，超过的留到下次；加完 15 秒后按 `market_mark_source` 核对已经跟随币安。
- **来源字段**（G0 契约）：`MarkPriceUpdated.source` 与 `/v1/market/{symbol}/mark-price` 的 `source` 为 `PLATFORM`（自算）或 `BINANCE`；跟随币安时 `basis` 是币安的 (mark − index) ÷ index。`FundingRateUpdated.source` 与 `/funding-rates` 的 `source` 同理：费率来自币安时事件的 `premium` 为空、`samples` 为 0（REST 为 `"0"` 与 0）。结算记录的来源存在 `market.funding_periods.source`（迁移 market 00009，之前的记录为 `PLATFORM`）；用流里预估值结算的也记 `BINANCE`，只在日志与 `market_funding_settled_total{source="BINANCE_ESTIMATE"}` 里区分。
- **审计**：`/internal/market/{symbol}/mark` 的 `mark` 带 `source`，另有 `funding_source`、`source_degraded` 与 `computed`（同一轮自算的标记价与指数价）。
- 指标：`market_mark_source{symbol}`（1 跟随币安，0 自算）、`market_mark_source_degraded{symbol}`、`market_mark_reference_age_seconds{symbol}`（-1 表示还没有）、`market_mark_reference_gap{symbol}`、`market_mark_stream_failures_total`、`market_mark_funding_fetches_total{result}`（`found`、`pending`、`failed`）。配置：U 本位 `BINANCE_FUTURES_REST_URL`、`BINANCE_FUTURES_STREAM_URL`，币本位 `BINANCE_COINM_REST_URL`、`BINANCE_COINM_STREAM_URL`（与合约数据共用，见下文）、`MARK_SOURCE_STALE_SECONDS`。
- 开关键 `market.reference_mark` 由 G0 契约加入已知开关；在此之前 `exchangectl flags set market.reference_mark --on --allow-symbols <合约> --force --reason …` 可先打开。
- 演练：`scripts/fault/mark-source-outage.sh`（只断到 `fstream` 的流量：约 10 秒后自算顶上、合约不降级，恢复后切回，见 [testing.md](testing.md)）。

## 参考行情：跟随哪些交易对（ADR-0010）

- 合约按自己的 `reference_symbol` 跟随币安永续（币本位设计 §3.2，2026-10-06 起；之前显示指数交易对的现货数据）：U 本位（`margin_type` USDT，如 `BTCUSDT`）在 `fapi`/`fstream`，币本位（COIN，如 `BTCUSD_PERP`）在 `dapi`/`dstream`；没有 `reference_symbol` 的（平台币的两个永续）显示平台数据。币本位的数量是张：ticker 与 K 线的成交量是张数，成交额是张数 × 面值（美元，不是币安给的币量），成交的计价额同样是张数 × 面值。
- 交易对表的 `reference_symbol`（币安符号，如 `BTCUSDT`）决定是否跟随：有它的交易对都跟随，没有的（测试服只有平台币 ASTRA-USDT；ETH-BTC 自 B4 起跟随 ETHBTC）始终显示平台数据，与 `market.reference_*` 开关怎么设无关：ticker 与 24 小时统计、K 线（REST 与频道）、盘口、成交、走势图、`tickers` 频道与 `/v1/market/summary` 都来自平台自己的 `trade.events` 与引擎盘口（2026-10-02 核对，单元测试覆盖）。`reference_multiplier` 是价格倍数（1000 倍计价的币，如 `1000PEPE-USDT` ↔ `PEPEUSDT`，倍数 1000）：适配器把币安的价格乘以倍数、数量除以倍数，成交额不变，之后一切都按平台的代码与单位处理。两个字段在 `deploy/instruments/test.json` 里维护，部署时幂等同步（见 [instruments.md](instruments.md)）。
- 行情服务每分钟重读一次映射，跟随的交易对或合约变了就全部重连。每个市场（现货、U 本位、币本位）一条组合连接（每个代码 `kline_1m` 与 `ticker` 两条；U 本位走 `/market/stream`），各自断线退避重连；每次连接先建流，同时用 REST 取一次 24h ticker（现货按代码列表一次取，合约市场取全部再挑）、补齐 1 分钟 K 线（从库里最新一根到建流那一分钟，最多一天，合约的存在合约代码下）；REST 请求按币安权重限速（见下文「REST 请求权重」），币安回 429/418 时按 `Retry-After` 暂停全部请求。行情中断保护（下文）只看现货连接。
- 旧的环境变量 `REFERENCE_SYMBOLS` 已去掉。

## 参考 ticker（`market.reference_ticker`）

开关按交易对生效（还需要 `market.reference_feed` 开着）：打开时 `GET /v1/market/tickers`、`/{symbol}/ticker`、`/summary` 与 `ticker:`、`tickers` 频道的最新价、24h 开高低、成交量、成交额、笔数、买一卖一都来自币安的 24h ticker（`<symbol>@ticker`，每秒一次），`updated_at` 是币安计算它的时间；合约显示它自己的币安永续的 ticker（期货 ticker 没有买一卖一，取自该合约的参考盘口，参考盘口不可用时取引擎盘口）。还在 `PREPARE` 的合约（开放前的币本位合约）不进 `/v1/market/tickers` 列表与 `tickers` 推送，单个合约的 ticker 照常可查。币安流中断时继续显示最后一条（`updated_at` 停住），客户端据此在 30 秒后显示"行情连接中断"；从未收到过参考 ticker 时显示平台自己的。开关关掉后下一次推送（500 毫秒内）恢复平台 ticker。

## 行情中断保护（`market.halt_on_feed_loss`）

- 状态（`GET /internal/market/feed`，不经网关，后台概览用）：`OFF`（`market.reference_feed` 关着或没有跟随的交易对）、`OK`（30 秒内收到过数据）、`DELAYED`（30 秒到 5 分钟没有数据）、`DOWN`（5 分钟以上）。服务启动或开关刚打开时从那一刻起算。
- `DOWN` 且开关打开：把跟随币安、处于 TRADING 的交易对置为 HALT（操作人 `market-data-service`，原因 `reference feed lost`），先记入 `market.feed_halts` 再改状态。数据恢复并持续 30 秒后，只把 `feed_halts` 里的交易对从 HALT 改回 TRADING；期间被运营改成别的状态的交易对只删记录、不动它。两个开关任一关掉时也会恢复。合约不受影响（它们有自己的只减仓降级）。
- 指标：`market_reference_feed_state{state}`（当前状态为 1）、`market_feed_halted_pairs`；告警 `MarketFeedHalted`。
- 参考符号核对（管理后台 C3，不经网关）：`GET /internal/market/reference-symbols/{symbol}` 返回 `{symbol, spot, futures}`，向币安的 `/api/v3/ticker/price` 与 `/fapi/v1/ticker/price` 各问一次（与其它请求共用 200 毫秒的间隔）。后台在交易对用上新参考符号前调用：币安不认识的符号会让按批读取的全部交易对的 ticker 失败。

## 参考 K 线（`market.reference_kline`，测试环境）

用户决定（2026-09-30）：测试环境成交太少，平台自己的 K 线几乎不动，图表一律显示币安的 K 线。开关 `market.reference_kline` 按交易对生效（还需要 `market.reference_feed` 开着）：

- 哪些交易对：跟随币安的交易对（有 `reference_symbol` 的，测试服是全部交易对：USDT 交易对与跟随 ETHBTC 的 ETH-BTC）用自己的参考数据，合约用它自己的永续（`/fapi/v1/klines`、`/dapi/v1/klines`）。没有参考数据的交易对与合约照常显示平台 K 线。
- 历史：`GET /v1/market/{symbol}/candles` 改为向币安取同周期的 K 线（`/api/v3/klines`，周期名与对齐方式和平台一致），同样的请求 5 秒内走缓存，已结束的历史页缓存 1 分钟；取不到时返回 `COMMON_UNAVAILABLE`。
- 实时：参考行情收到的每条 1 分钟推送，在服务里累加成各周期的当前 K 线（开高低收、成交量、笔数），随每 500 毫秒一次的推送发到 `market.candle.events`，前端的 `candles:{symbol}:{interval}` 频道和平台 K 线一样收到；服务启动后第一次遇到进行到一半的周期，先向币安取这一根的当前值再累加。这些交易对不再推送平台自己的 K 线；ticker 见上一节，盘口与成交见下一节。
- 测试服设置：`exchangectl flags set market.reference_kline --on --deny-symbols ETH-BTC --reason "..."`，`market.reference_ticker`、`market.halt_on_feed_loss` 同样打开。ETH-BTC 没有 `reference_symbol`，本来就显示平台数据；端到端 `marketdata.sh` 在它上面成交后检查平台 K 线与 ticker。
- 数据授权：参考数据给客户端看同样受 §11.9 限制，只在测试环境用；上线前关掉开关，或换成有授权的数据源。

## 参考盘口与成交（`market.reference_depth`，阶段 4 B4）

开关按交易对生效（还需要 `market.reference_feed` 开着；测试服对全部跟随的交易对打开，见 `scripts/ops/house.sh flags`）。打开时该交易对的公共盘口（REST 深度、`depth:` 频道）与公共成交（REST trades、`trades:` 频道）都是币安的；HOUSE 按同一份盘口提供流动性（[market-maker.md](market-maker.md)），所以用户看到的就是能成交的价格。

- 币安 U 本位合约的推送按类别分路径（2026-10-06 实测）：盘口在 `/public/stream`（旧的 `/stream` 也只剩盘口），成交、标记价、K 线与 ticker 只在 `/market/stream`；币本位 `dstream` 与现货仍全在 `/stream`。所以合约的盘口与成交是两条连接：盘口连接断了整组重来（盘口重新取快照）；成交连接由适配器自己保持，断了退避重连（1 秒起，最长 30 秒，5 分钟没有成交也重连），盘口不受影响，日志 `reference trade stream failed`，同样计入 `market_reference_book_stream_failures_total`。
- 本地盘口（`internal/marketdata/domain/localbook.go`，币安"如何正确在本地维护一个订单簿"的做法）：按市场（现货、U 本位、币本位）分组，每个连接最多 25 个交易对或合约（`<symbol>@depth@100ms` 与 `@aggTrade` 共 50 个流；标记价另有连接，每个最多 200 个合约，见上文；K 线与 ticker 每个市场一条连接）。永续合约只有 `BINANCE_FAST_DEPTH`（默认 `BTC,ETH`）里的币用 `@depth@100ms`，其余用 `@depth@500ms`（币本位设计 §3.4：合约扩到约 109 个时 `market.depth` 的量要在测试服 Redpanda 的 2 GB 以内；现货没有 500 毫秒的流，全部 100 毫秒）。先缓存增量，再逐个用 REST 取快照（现货 `/api/v3/depth?limit=1000`，合约 `/fapi/v1/depth`、`/dapi/v1/depth`，500 毫秒的合约取 500 档），丢掉快照之前的增量；现货按 `U`/`u`、合约按 `pu` 检查连续性，断了就重新取快照（`market_reference_book_resyncs_total`）。快照都取过之后才补 REST 的最近成交，且只补还没有成交的（重连保留流里来的；500 毫秒的永续不补，见下）。1000 倍计价的币价格乘、数量除以倍数。
- 跟随的交易对或合约变了（上架、下架、参考映射改了），只重启丢了交易对或映射变了的分组，其余盘口不动（审查 ET ②：原来每次都重启全部分组，所有快照与最近成交同时重取，超过币安的请求权重）。没有分组的（新上的，或重启分组里剩下的）先补进同市场里空位最多的那一个分组（只重启它），补满了再另起分组，零星上架不会留下一串小连接（审查 EX，C42）。
- REST 请求权重（`adapters/binance/weight.go`）：币安按 IP 限每分钟权重（现货 6000，U 本位、币本位各 2400；1000 档快照现货 50、合约 20，500 档合约 10，合约 aggTrades 20，K 线 1–10）。本服务在现货主机用限额的 80%、两个合约主机各用一半（另一半留给合约数据的轮询与突发），超了就排队等最早的权重出窗口；币安回的 `X-MBX-USED-WEIGHT-1M` 到限额的 90% 时，该主机停到下一分钟（高于两种预算，本服务自己的请求不会触发它；C42）。429/418 仍按 `Retry-After` 全部暂停。请求之间另有 100 毫秒间隔。为省权重：500 毫秒的永续不取 REST 最近成交（只靠流）；重连补 K 线只要缺的分钟数（几分钟的缺口一页权重 1）；`BINANCE_FAST_DEPTH` 的币在各自分组里排在最前、先取快照。合约扩到 109 个后服务刚启动时，U 本位约 90 个合约的快照（约 1,000 权重）按每分钟 1,200 排开，一分钟左右陆续可用，BTC、ETH 最先；现货是另一个主机，不受影响。
- 负载实测（ET ③，2026-10-07 03:1x，87 个交易对 + 109 个合约，其中 107 个跟随币安；括号里是上架前）：上架部署后 5 分钟内 0 个 429，197 个参考盘口全部同步；`market.depth` 参考增量约 501 条/秒（311）、快照约 20 条/秒（10），参考成交约 102 条/秒（32）；Redpanda 内存不变（1.92 GiB，`--memory 2G` 是预分配）；market-data 内存 162 MiB（115），超过默认限额 192 MiB 的八成，compose 改为 `mem_limit: 384m`、`GOMEMLIMIT: 320MiB`；CPU 约半个核；主机可用内存约 3.2 GB。
- 可用的条件：已同步，且它的连接 5 秒内收到过消息（按连接算，冷门币盘口不变也不会被当成断流）。不可用时该交易对退回平台自己的盘口与成交（转发引擎的 `market.depth.internal`），恢复后重新发快照。
- 发布：每 100 毫秒一轮，变化的交易对发 `DepthUpdate`（与上次发出的前 200 档比较的差异，带 `prev_sequence`），每 10 秒与刚开始显示时发 `DepthSnapshot`，没有变化时每秒一条空的 `DepthUpdate` 作心跳（`taken_at` 是连接最后收到消息的时间）。公共 sequence 按交易对递增，起点是服务启动时刻（微秒），重启后不会回退；不显示参考市场的交易对每次转发引擎快照也占一个 sequence。成交按批发 `TradesPrinted`（`market.trades`）；平台自己的成交只转发这一批里新应用的（按 sequence 判断），`trade.events` 重投时不会重复出现在成交列表里。REST 的最近成交在启动时先从币安取一次。
- 合约的盘口与成交用它的 `reference_symbol`：U 本位在 `fapi`/`fstream`，币本位在 `dapi`/`dstream`（快照 `/dapi/v1/depth`，盘口与成交在同一条 `/stream` 连接；数量是张），标记价的盘口中间价与溢价指数也用它（币本位的冲击名义是张数，冲击价按张数折算的币价值平均：张数 ÷ Σ(张 ÷ 价)）。
- 指标：`market_reference_book_age_seconds{symbol}`（距上次变化的秒数，未同步为 -1）、`market_reference_book_resyncs_total`、`market_reference_book_stream_failures_total`；告警 `ReferenceBookStale`（不同步或 30 秒没变，持续 2 分钟）。
- 日志：`reference book stream failed`（带交易对数，按 1 秒起、最长 1 分钟退避重连）、`reference book snapshot not loaded`、`reference books: followed symbols changed`。

## 价格叠加（`market.overlay`，通用价格控制 J1）

价格事件（market-sim 的 `OVERLAY` 事件，J2）把一个跟随币安的现货交易对在平台上的价格整体乘一个随时间变化的乘数 f(t)：先升到目标、保持、再回到 1，回到 1 即与币安实时价一致（契约见 [J0 契约](../设计-通用价格控制-J0契约-2026-10-07.md)）。

- **接收**：market-sim 每秒 `PUT /internal/market/overlay/{symbol}` `{"factor", "until", "risk", "event_id", "seq", "ends_at", "started_at"}`，`svcsign` 键 `sim`（`OVERLAY_API_SECRET`，服务器 `market/overlay.env`，缺了启动时告警、推送一律 401）；乘数 0.1–1.9，`until` 在 15 秒内；`ends_at`（可省）是事件按日程回到 1 的时刻，省了按这个事件第一次推送后 10 分钟计；`started_at`（可省）是事件的开始时刻，省了按这个事件在这里的第一次推送计（K 线据此判断一分钟是否开始于事件之中，market-data 中途重启也不出影线，审查 C58 ②）；启动后还没读到交易对清单时答 503 `MARKET_OVERLAY_NOT_READY`（而不是 409 `MARKET_NOT_FOLLOWED`，后者 market-sim 当作永久拒绝、会取消事件；启动时先读一次清单，最多等 10 秒，instrument-service 不应答就先起服务、之后按需再读，审查 C58 ①、C59）；同一事件 `seq` 变小的丢弃（计 `stale`），另一个事件正在叠加 409 `MARKET_OVERLAY_BUSY`，不跟随币安的交易对 409 `MARKET_NOT_FOLLOWED`，开关关着 409 `MARKET_OVERLAY_OFF`。过了 `until` 或 5 秒没收到推送、开关关掉、或 `DELETE` 同一路径，立刻回到 1；不存库，服务重启即回 1。事件的最后一次推送是 `"1"`（J2）：当即结束叠加，这个事件此后 `seq` 不更大的推送都当作过期丢弃，交易对随即可以接下一个事件。`GET /internal/market/overlay` 列出乘数不是 1 的交易对（含 `ends_at`）。
- **内网参考价** `GET /internal/market/{symbol}/reference` 另有 `followed`（币安跟随这个交易对：可以叠加）、`source_price`（币安原价）与 `overlay_factor`（这个价用的乘数，`"1"` 即没有）；`price` 是平台在用的价（乘过的）。`?for=risk` 要的是风险估值用的价：事件 `risk` 时乘过，不连带（`risk` 为 false）时是币安原价——杠杆的估值读它（审查 GD ①，见 [margin.md](margin.md)）。market-sim 建事件时读它判断交易对与开始价，模拟市场的 BTC/ETH 驱动价用 `source_price`（审查 GD ④：平台币跟着真的 BTC 走，不跟着突刺走）。
- **作用**（乘数不是 1 的交易对）：
  - 价格都放到该交易对或合约的价格步长上（instrument-service 的 `tick_size`；币安发来的价带 8 位小数，按它自己的小数位会得到 85433.43740904 这样不在步长上的价；不知道步长时按价格去掉尾零后的小数位）；
  - 参考盘口（公开的 `market.depth` 与 `/v1/market/{symbol}/depth`，HOUSE 照它报价）：每档价格 × f，买价向下、卖价向上取到步长，落在同一价的合并，数量不变；乘数变了就发快照（不发每档都变的增量），消息带 `overlay_factor`；
  - 参考成交（`market.trades` 与 REST 最近成交）：每笔在到达时按当时的 f 换算，之后不变——事件前后的成交保持各自的价（审查 GD ⑤）；
  - ticker：最新价（与现货的买一卖一）× f、涨跌按币安的开盘价重算，事件中出现过的最高与最低价留在 24 小时高低里一天；
  - K 线：事件碰到的那一分钟按叠加后的收盘价（约每秒一次）走开高低收，存进 `reference_candles` 并标 `overlay`。事件开始的那一分钟保留事件之前的部分（开盘价与那时的高低是币安的）；事件中途开始的分钟只用乘过的价——否则每根都带一根回到币安价的影线（审查 C57 ①）。market-data 在某一分钟中途重启时，这一分钟从重启后的第一次推送重新记（重新取种）：事件开始前的部分仍是币安的开高低，之后按当时的乘数缩放币安这一分钟的开高低，重启前这一分钟里叠加出的更高（低）点不保留——事件开始的第一分钟内重启也是如此（审查 C59）。各周期的开放 K 线（REST 与推送同源，都是按叠加后的 1 分钟更新聚合的那一根）：服务启动后中途读入的周期从币安读入后，再叠上库里该周期内被事件碰到的分钟（`withTouched`，审查 C64：此前 4 小时与 1 天这类排在后面读入的周期，若在事件之后才读入，开放 K 线没有突刺，收盘后才从历史里补上，1 小时图有而 4 小时图没有）；先读库里被碰到的分钟、再向币安读，读库失败时这次不起头，也不向币安发请求，与读币安失败一样等下一次更新再排队读（审查 C65 ①：用不带突刺的那根起头，月线要等一个月才补上；C66：库出故障时不白花币安的请求额度）；读库失败后 5 秒内（`storeRetry`）不再排队、已排着的也先不读，免得每秒一次的 1 分钟更新每次都读库、各记一条告警（审查 C67 ③）。这样的分钟不会被币安的数据覆盖、不随 7 天清理删除；图表从币安读历史后把它们叠上去——1 分钟 K 线用它的开高低收，更长周期的高低取二者的极值、开盘与收盘在它是第一或最后一分钟时取它的（成交量仍是币安的；审查 GD ③）。所以收盘后的 K 线与 sparkline 里突刺都还在。没碰到的分钟原样；
  - 内网参考价 `GET /internal/market/{symbol}/reference`（交易服务的价格带与市价保护价锚点）× f；
  - `risk`（默认开）：以该交易对为指数的永续，指数价的币安源 × f，标记价在叠加期间改为自算（`PLATFORM`，即使 `market.reference_mark` 开着），结束后按 C40 的回切规则——币安标记价连续 5 秒新鲜才回到 `BINANCE`（审查 GD，契约 §8 第 2 点）；永续自己的参考盘口、成交与 ticker 也 × f。`risk` 关时永续一概是币安原价。
- 指标 `market_overlay_factor{symbol}`、`market_overlay_ends_at_seconds{symbol}`（都只在不是 1 时有）、`market_overlay_pushes_total{result}`（`ok`、`stale`、`refused`）；告警 `MarketOverlayStuck`：事件按日程回到 1 的时刻（`ends_at`）过了一分钟乘数还不是 1——同一交易对接连几个事件不会误报（审查 GD）。急停：`DELETE /internal/market/overlay/{symbol}`（签名）或关开关 `market.overlay`。
- HOUSE 在盘口带 `overlay_factor` 时每档只报 `OVERLAY_QUOTE_FRACTION`（默认 0.25），见 [market-maker.md](market-maker.md)。

## 合约数据（`market.futures_data`，设计 2026-10-06 §3.3，批次 G3b）

合约页的「数据」面板与合约数据总览用币安的合约统计与爆仓，只展示、不参与任何计算。开关 `market.futures_data` 全局生效：打开时读取；关掉后不再请求币安，但接口照常返回库里已有的数据。代码在 market-data-service 里以 `futures_stats` 开头的文件（`internal/marketdata/{ports,adapters/binance,adapters/postgres,adapters/instruments,application,transport/httpapi}/futures_stats.go`、`cmd/market-data-service/futures_stats.go`），网关一侧在 `internal/gateway/wsliquidations.go`，ClickHouse 投影在 `internal/analytics/futures_liquidations.go`。契约见 `api/openapi/market.yaml` 与 [G0 契约](../设计-币本位永续-G0契约-2026-10-06.md) §4.2。

- 哪些合约：每 10 分钟从 instrument-service 读一次两种保证金类型的全部合约（`ListContracts` 带 `margin_type=ALL`；服务的其余部分在 G2 之前仍只看线性合约；下架的除外，`CANCEL_ONLY` 的照样取数）。合约的 `reference_symbol` 就是它跟随的币安合约（U 本位 `BTCUSDT`，币本位 `BTCUSD_PERP`），币安的永续列表（`exchangeInfo`，U 本位约 1 MB，每小时读一次）里在交易的才取；币本位的统计按 pair 取（来自 `exchangeInfo`）。没有 `reference_symbol` 的（ASTRA 两个永续）或币安不再交易的不取，接口返回 404 `MARKET_NO_FUTURES_DATA`（协调会话 20:45；服务刚启动、还没读到合约列表时先照库里已有的答）。
- 指标：持仓量 `open_interest`（`openInterestHist`）、全市场多空账户比 `long_short_account`、大户账户比 `top_long_short_account`、大户持仓比 `top_long_short_position`、主动买卖量 `taker_ratio`（U 本位 `takerlongshortRatio`，币本位 `takerBuySellVol`，比值由量算出、保留 4 位）、基差 `basis`，周期 5m/15m/1h/4h/1d；资金费率历史 `funding`（`fundingRate`，按结算点，不分周期）。`values` 的字段：`open_interest`（币，币本位为张）与 `open_interest_value`（美元：U 本位为币安的 USDT 值，币本位为张数 × 面值；币安原给的是以币计的值）、`long_short_ratio`/`long`/`short`、`buy_vol`/`sell_vol`/`buy_sell_ratio`、`basis`/`basis_rate`/`futures_price`/`index_price`、`funding_rate`/`mark_price`。
- 读取：每个保证金类型的每个指标各一条循环，每次取到期最早的一个序列。时间点在周期结束约 70 秒后去取：持仓量、多空比与基差是该时刻的快照；主动买卖量的时间是周期起点，周期结束后才发布，所以晚一个周期。首次每个序列取最近 500 点（4h、1d 即来源的 30 天；存下后超过 15 天的由每小时的清理删掉），以后从库里最新一点往后补（一页 500 个周期，空页且整页已过去就跳过）；该到的点没到，等待从 1 分钟起翻倍，最长为周期的四分之一（至多 15 分钟）。资金费率每小时过 1 分 30 秒取一次。合约当前的持仓量每分钟更新一次，只在内存里，供总览：U 本位向币安取（`openInterest`）；币本位取库里该合约最新的 5 分钟点，即面板曲线的末端（审查 A71，见下文「已知差异」），库里还没有点时总览不显示。两种都只在计数时刻 30 分钟以内当作当前值：币本位的序列停了、U 本位读取一直失败或开关关着时，过了 30 分钟总览就不显示（A80 ②）；总览的 `open_interest_at` 是计数时刻（A80 ③）。
- 限频：与参考行情的请求队列分开。`futures/data` 的六个接口按主机共用一份预算，每 333 毫秒一次（每 5 分钟 900 次；币安标注每 IP 每接口 1000 次，没说接口之间是否共用，按共用算，审查 EK ③）；`fundingRate` 每 1.5 秒（币安与 `fundingInfo` 共用每 5 分钟 500 次，标记价也会用），`openInterest` 每 100 毫秒，`exchangeInfo` 每秒。1h、4h、1d 的序列按各自的固定偏移错开（周期的四分之一内，最多半小时），整点与 UTC 0 点不会同时到期。收到 429/418/403 按 `Retry-After`（没有则 1 分钟）、451（地区）按 10 分钟暂停该主机的全部请求。约 105 个合约时 `fapi` 平常每 5 分钟约 690 次，UTC 0 点前后排队几分钟；一个保证金类型的币安合约列表读不到时沿用上次读到的（审查 EK ④），从没读到过才整次失败；列表失败的日志 10 分钟最多一条。
- 存储：`market.futures_stats(symbol, metric, period, ts, data)`（迁移 market 00007），`data` 是字符串值的 JSON；每个周期只留图表可能要的 500 点（保留 501 个周期长度，最多 15 天——Postgres 只留半个月，用户 2026-10-10 决定 M1；之前为 30 天），资金费率留 15 天；约 105 个合约时约 93 万行（30 天时约 120 万行）。所以 1h 以上的周期与资金费率图最多 15 天的点。爆仓在 `market.futures_liquidations`（迁移 market 00008）留一天。每小时清理一次。
- 接口（不需登录）：`GET /v1/market/{symbol}/futures-data?metric=&period=&limit=`（`period` 默认 5m、资金费率不收；`limit` 默认 30、最多 500；`points: [{time, values}]`，旧在前；缓存 30 秒）；`GET /v1/market/{symbol}/liquidations?limit=`（最近一天、默认 50、最多 100 条，新在前；缓存 5 秒）；`GET /v1/market/futures/overview`（两种保证金类型的全部未下架合约：标记价、指数价、当前资金费率与下次结算时间、当前持仓量、美元价值与计数时刻 `open_interest_at`（U 本位为币安 `openInterest`，币本位为最新的 5 分钟点；超过 30 分钟为 null）、24 小时涨跌与成交额、`futures_data` 是否有币安数据；缓存 5 秒）。网关的 `/v1/market/{symbol}/*` 代理即可到达，路由表不用改。
- 爆仓：订阅 `fstream` 与 `dstream` 的 `/market/ws/!forceOrder@arr`（全市场，币安每个合约每秒最多推一条；2026-10-06 实测币安 U 本位的成交、标记价、爆仓等行情流只在 `/market` 路径下推送，`/ws`、`/stream` 仍能握手但只剩深度；币本位的全市场爆仓流里也是 U 本位合约，按保证金类型过滤掉），只留我们的合约，换算成持仓方向（卖单即多头被平）、成交量与美元价值（U 本位均价 × 数量，币本位张数 × 面值），每秒一批：写入 `market.futures_liquidations`，再发到 Kafka `market.liquidations`（`LiquidationOccurred`，按合约分区，保留一天）。网关转发到公共频道 `liquidations:{合约}`（不给新订阅者补发），analytics-consumer 用单独的消费组 `analytics-liquidations` 写进 ClickHouse `futures_liquidations`（7 天，见 [analytics.md](analytics.md)）。排队超过 1,000 条的丢弃并计数；15 分钟没有消息就重连（安静的市场是正常的）。
- 指标：`market_futures_stats_requests_total{margin,metric,result}`（`metric` 另有 `open_interest_now`，只有 U 本位，币本位的当前值读库不计）、`market_futures_stats_points_total{metric}`、`market_futures_liquidations_total{margin,result}`（`relayed`、`dropped`、`failed`）、`market_futures_liquidations_retried_total{margin}`（已存入但第一次没发出去、发了第二次的；两次发的是同一个信封，事件 ID 不变，消费方按 ID 去重，C40 ⑥）。告警 `FuturesDataFailing`：某个保证金类型 15 分钟里读取全部失败（限频、网络或币安），持续 5 分钟。
- 日志：`futures statistics: read failed`（每条循环 10 分钟最多一条，带这期间的失败次数）、`listing failed`、`open interest failed`、`liquidation stream failed`、`liquidations not stored or published`、`futures statistics purged`、`futures liquidations purged`。
- 已知差异：币本位的持仓量币安有两个口径。`/dapi/v1/openInterest`（symbol=BTCUSD_PERP）与 `openInterestHist`（pair=BTCUSD、contractType=PERPETUAL 的 `sumOpenInterest`，面板曲线用它）测试服同一时刻实测为 12,589,877 张与 3,336,618 张（后者的 `sumOpenInterestValue` 为 3,899，以 BTC 计），约 3.8 倍，ETHUSD 约 4 倍；两条路径都按 张 × 面值 算美元，不是单位错。总览的币本位当前值因此改取库里最新的 5 分钟点（审查 A71），与曲线一致、最多晚约 10 分钟；U 本位不变，仍用 `/fapi/v1/openInterest`。
- 配置：币本位地址 `BINANCE_COINM_REST_URL`、`BINANCE_COINM_STREAM_URL`（默认 `https://dapi.binance.com`、`wss://dstream.binance.com`），U 本位沿用 `BINANCE_FUTURES_REST_URL`、`BINANCE_FUTURES_STREAM_URL`。
- 数据授权：同参考行情，只在测试环境用（ADR-0010）。

## 故障与处理

| 情况 | 表现 | 处理 |
|---|---|---|
| 币安行情中断（`MarketFeedHalted`） | `/internal/market/feed` 为 `DOWN`，跟随的交易对被置 HALT；ticker 的 `updated_at` 停住 | 查 `reference feed failed` 日志与出网；恢复后 30 秒自动放开；要提前放开就关掉 `market.halt_on_feed_loss` |
| 币安盘口断流（`ReferenceBookStale`） | 5 秒后该交易对的公共盘口退回平台自己的，HOUSE 发空簿、不再成交（`market_house_active` 为 0） | 自动重连并重新取快照；`scripts/fault/reference-outage.sh` 演练 |
| 币安标记价陈旧（`MarkPriceSourceDegraded`） | `/v1/market/{symbol}/mark-price` 的 `source` 为 `PLATFORM`，`/internal/market/{symbol}/mark` 的 `source_degraded` 为 true；`market_mark_reference_age_seconds` 超过 10；交易照常 | 查 `reference mark stream failed` 日志与到 `fstream`/`dstream` 的出网；自算价格已顶上，不用处理只减仓；恢复后自动切回。长时间不恢复又想停掉告警时关掉该合约的 `market.reference_mark` |
| 合约降级（`ContractDegraded`） | `mark-price` 的 `degraded` 为 true，`updated_at` 停住；`market_index_sources` 为 0 | 查参考行情（`market_reference_age_seconds`、开关 `market.reference_feed`、`reference feed failed` 日志，见 [market-maker.md](market-maker.md)）；恢复后确认标记价正常，再按合约服务手册解除只减仓（人工，或等合约服务的 `AUTO_RESUME_AFTER`） |
| 市场服务重启 | 深度最多 10 秒为空；K 线、ticker 从库恢复 | 自动 |
| PostgreSQL 不可用 | 成交批次写库失败，消费者退避重试，积压上升 | 恢复后自动重载并继续；成交量不会重复累加 |
| 引擎重启或切换 | 深度更新暂停，恢复后继续（sequence 不回退） | 自动；客户端 `prev_seq` 不连续时重新订阅 |
| 需要重建 K 线 | — | 停服务，清空 `market.candles`、`market.trades`、`market.symbols`，删除消费组 `market-data` 的位移后重启，会从 `trade.events`（保留 30 天）重算 |

端到端检查：`scripts/e2e/marketdata.sh`（参考行情的映射、ticker、概览、K 线翻页与 `tickers` 频道；REST 与 WebSocket 围绕一笔成交的全部推送）。
