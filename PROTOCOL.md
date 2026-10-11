# robot 协议

robot 是 QQ 官方机器人的连接层。它替你连 QQ 的网关、管凭证、扛断线，然后把官方的
事件**原样**递给后端；后端按**官方的字段**发动作，robot 打到官方接口上。

```
QQ 官方  ←──WSS──→  robot  ──反向 WebSocket──→  你的后端（任意语言）
```

**robot 主动拨号**。后端起 WS 服务等着，robot 连上去，断了自己重连。后端可以随便
重启，QQ 那条长连不受影响。

## 设计原则：不翻译

本协议**不定义自己的消息格式、字段名或语义**。事件是 QQ 推过来的原文，动作是 QQ
接口的路径和请求体。

所以这份文档很短，**真正的字段定义在[腾讯的文档](https://bot.q.qq.com/wiki/develop/api-v2/)里**。robot 出新版本也不会
改这些——QQ 加字段，后端当天就能用。

为什么这么定：翻译层是 bug 的来源。字段漏建模、错误码只认了一半、平台的 id 硬塞进
另一套编号——这些问题在透传里根本不存在，因为没有"建模"这一步。

代价是后端跟 QQ 绑定，换不了平台。这是明码标价的取舍：你要的就是把官方能力吃干净。

## 连接

robot 连后端时带这几个头：

```
X-Bot-Id:      <config.bot_id>
X-Protocol:    robot/1
Authorization: Bearer <access_token>     # 配了才带
User-Agent:    robot/<version>
```

一帧一个 JSON 对象，不分片、不压缩。

`bot_id` 是配置中必填的机器人实际账号，与开放平台的 `app_id` 不同。
连接头 `X-Bot-Id` 和 `ready.data.bot` 都使用这个账号；`app_id` 继续用于 QQ 鉴权。

## 帧

四种，靠 `type` 区分。

### `event` — QQ 的事件（robot → 后端）

```json
{ "type": "event",
  "payload": { "id": "...", "op": 0, "s": 42,
               "t": "GROUP_AT_MESSAGE_CREATE", "d": { ... } } }
```

`payload` 是 QQ 网关下行帧的**完整原文**，一个字节没动，字段也是 QQ 自己的名字：

| | |
|---|---|
| `t` | 事件类型，**区分事件靠它** |
| `d` | 事件内容，**每种事件结构完全不同**，没有共同外壳 |
| `s` | 序列号，robot 用来发心跳和 resume |
| `id` | 事件 id。**通知类事件被动回复要的 `event_id` 就是它**，在最外层，不在 `d` 里 |
| `op` | 恒为 `0`（Dispatch）。其余 opcode 是连接管理，robot 自己消化 |

嵌一层而不是摊平，是为了留出干净的信封字段名 —— `op` 在 QQ 那边是数字 opcode，
拿来当帧类型会打架。

robot 只转发 op 0。hello / heartbeat / identify / resume / reconnect 那些 robot
自己处理完就完了，不往上递。**webhook 专用的 op 12 / 13 不实现**——robot 是主动拨号
的角色，不起 HTTP 服务，回调地址验证那套用不上。

### `call` — 调官方接口（后端 → robot）

```json
{ "type": "call", "echo": "随便什么值",
  "method": "POST",
  "path": "/v2/groups/ABCD.../messages",
  "body": { "content": "收到", "msg_type": 0, "msg_id": "ROBOT1.0_xxx" },
  "passive": "auto" }
```

`path` 和 `body` 照[官方文档](https://bot.q.qq.com/wiki/develop/api-v2/)写。robot 补上域名和
`Authorization`，别的不动——**`body` 原样发给 QQ**。

`echo` 原样回给你，拿它对上是哪次调用。不填就不回执。

### `result` — 回执（robot → 后端）

```json
{ "type": "result", "echo": "随便什么值", "status": 200,
  "body": { "id": "ROBOT1.0_zzz", "timestamp": "...", "ext_info": { ... } },
  "trace": "4a8a61565b909f199b1ec169fdd6f49e" }
```

`status` 是 HTTP 状态码，`body` 是 QQ 的响应原文（失败时里面有 `err_code` /
`message`）。`trace` 是官方排障要的那个链路号，从 `X-Tps-trace-ID` 头或响应体里取，
有就带上。

**HTTP 错误不算 robot 的错误**：QQ 回 403，你就拿到 `status: 403` 和它的原始错误体。
robot 不把它折成自己的错误码，那样你就看不见 `err_code` 了。

robot 自己出错（网关没连上、path 不合法）时 `status` 给 `0`，`body` 是
`{"error": "..."}`。

### `robot` — robot 自己的状态（robot → 后端）

```json
{ "type": "robot", "event": "ready",
  "data": { "bot": "102134274", "name": "小助手", "openid": "...", "version": "v0.1.0" } }

{ "type": "robot", "event": "gateway", "data": { "up": false, "reason": "..." } }
```

`gateway.up` 为 `false` 表示 QQ 那条长连断了，**事件停了**。重连成功会再来一条
`up: true`，断开期间的事件 QQ 会补推。

`call` 不受影响——它走的是 HTTPS，跟网关是两条独立的路，网关断着照样能发消息。但
被动回复的凭据来自事件，事件停了就只剩主动消息可发，那要额度也要过审。

## robot 自己的接口

QQ 没有的东西走 `/robot/` 前缀，跟透传部分泾渭分明：

| path | 干什么 |
|---|---|
| `GET /robot/groups` | 群名册（QQ 没有"列出我在哪些群"的接口，见下） |
| `GET /robot/status` | 网关状态、版本、机器人 openid、token 剩余时间 |
| `GET /robot/passive` | 这个会话还能免费回几次（见下），只看不动 |

**`/robot/` 开头的 robot 自己答，其余一律转发给 QQ。**

规则是「非 `/robot/` 即转发」，不是白名单 —— QQ 的路径不止 `/v2/`（还有 `/gateway`、
`/guilds/...`、`/users/@me` 这些），而且它随时会加新的。数量上 `/robot/` 这半边会
一直很少。

## 回复和引用是两回事

这两个名字像，作用完全不同，**别混**：

| | 字段 | 作用 | 值从哪来 |
|---|---|---|---|
| **被动回复** | `msg_id` + `msg_seq` | 决定这条**免费**，还是烧主动消息额度、走审核 | `msg_id` 是事件的 `d.id`；`msg_seq` 由 robot 盖 |
| **引用显示** | `message_reference` | 界面上那个**引用气泡** | 事件 `d.message_scene.ext` 里的 `msg_idx` |

两者独立：可以被动回复而不显示引用（最常见），也可以主动消息带引用。

**两个值都在事件里，robot 不替你记。** 收到事件时原样留着，发的时候带回去。
`msg_seq` 例外，那个让 robot 盖：

```json
{ "type": "call", "echo": "1", "method": "POST",
  "path": "/v2/groups/ABCD.../messages",
  "body": {
    "content": "收到",
    "msg_type": 0,
    "msg_id": "ROBOT1.0_xxx",
    "message_reference": { "message_id": "REFIDX_xxx" }
  },
  "passive": "auto" }
```

`msg_seq` 是同一条 `msg_id` 的第几次回复。**别自己数，在信封上写 `passive: "auto"`
让 robot 盖**（见下一节）。

这串号是**跟着 `msg_id` 走的，不是跟着「这次处理」走的**：推送也能借走同一条凭据，
取的是同一个池。两边各数各的，中间插一条推送就会发出两个一样的 `msg_id` + `msg_seq`，
QQ 回 `40054005 消息被去重` 把后一条丢掉——而且两个进程两个计数器，各自加锁也堵不住。
robot 看得见全部收发，是唯一能把一张凭据上的号发全的地方。

平台的规矩（照抄官方，robot 不代管）：

- 被动凭据群聊 **5 分钟**、单聊 **60 分钟**内有效
- 同一条 `msg_id` 最多回 **5 次**（单聊 4 次），相同的 `msg_id` + `msg_seq` 重复发会失败
- 超了就别带 `msg_id`，那样是主动消息，要额度也要过审
- 群里的 `message_reference.message_id` 必须是 `REFIDX_xxx`，填成 `ROBOT1.0_xxx` 不认

### 推送时蹭一下还没过期的凭据

上面那套是「回应手上这条事件」，值都在事件里，robot 不插手。**推送**是另一回事：
想发点跟任何消息都无关的东西，又不想烧主动消息额度。这时候要知道「这个会话最近
那条是什么、还剩几次」—— 那是状态，而且 robot 记得比后端准：它看得见全部收发，
后端未必订了全部事件。

在**信封上**写 `passive: "auto"`，robot 就替这次调用找一条（回复也写，见下）：

```json
{ "type": "call", "echo": "1", "method": "POST",
  "path": "/v2/groups/ABCD.../messages",
  "body": { "content": "早安" },
  "passive": "auto" }
```

回执里如实说走的哪条路：

```json
{ "type": "result", "echo": "1", "status": 200, "body": { ... },
  "passive": { "used": true, "seq": 3, "msg_id": "ROBOT1.0_xxx" } }
```

`used: false` 就是没借到，这条烧的是主动消息额度。

写了 `passive: "auto"`，就是把**「这条怎么发」整个交给 robot**。你只管发什么，
它按手上的账三步退让：

1. `body` 里写了 `msg_id` / `event_id`（你手上有事件，指定了回哪条）→ 还能用就用它
2. 那条过期了、五次回满了，或者 robot 没见过它 → 换这个会话最新那条
3. 一条能用的都没有 → **把凭据摘掉走主动消息**，要额度也要过审，但至少发得出去

第三步是有意的：攥着一张必定被拒的凭据发过去，只会换回一个 `40054xxx`，消息就
没了。所以哪怕你用的是「回复手上这条事件」那种发法，robot 也可能把它改成主动
消息发出去 —— 回执里的 `used` 说的是真话，想知道烧没烧配额看它。

第二步里「robot 没见过它」只可能是 robot 自己重启过：`observe` 不挑事件类型，凡
是带会话标识的都记下了，你手上能有的凭据它都有。这种时候不猜——赌一张可能已经
死掉的凭据，输了这条消息就没了，不如退一步。

另外两条规矩：

- **默认不碰**。不写 `passive` 就一个字节不改，透传承诺不破
- 只对发消息那两条路径生效（`/v2/groups/{id}/messages`、`/v2/users/{id}/messages`），
  别的接口没有「会话」这回事

想先问清楚再决定，`left` 是还能免费回几次，只看不动：

```json
{ "type": "call", "echo": "2", "method": "GET", "path": "/robot/passive",
  "body": { "scene": "ABCD..." } }

→ { "scene": "ABCD...", "left": 3, "expires_at": 1789556000 }
```

> 把这件事的性质说清楚：凭据来自这个会话最近那条消息，跟你要推的内容未必有关系，
> 本质上是**借别人那条消息的免费额度**。QQ 只校验凭据有效、在窗口内、`msg_seq`
> 不重复，不校验你是不是真在回复它。所以留成信封上的显式开关而不是无条件的默认
> 行为 —— 腾讯哪天收紧，靠这个跑的推送会一起挂，那时候你至少知道自己用了它。
>
> 群里看不出区别：引用气泡是 `message_reference` 的事，跟 `msg_id` 无关。

## robot 存什么

**落盘：**

| 文件 | 存什么 | 为什么要留 |
|---|---|---|
| `data/bot.json` | 机器人自己的 openid | 只能从 `bot_state` 问，那是个群接口——被踢光群之后就再也问不出来了 |
| `data/groups.json` | 群名册 | 靠观察消息一点点攒的，丢了得等流量重新喂 |
| `data/logs/` | 按天切分的日志 | |

**只在内存：**

- access token 和过期时间——2 小时寿命，重启一次 HTTP 换回来
- 网关 session_id 和 seq——只给断线 resume 用

**一概不存：**

消息相关的**任何东西**：没有 id 映射表，没有消息历史。

唯一的例外是被动回复凭据和它上面的 `msg_seq`：每个会话一条，群 5 分钟、单聊 60
分钟就过期，而且只在后端写了 `passive: "auto"` 时才动用。它也**不落盘** —— 存一个五分钟后必定失效的
东西没有意义，读出来也是废的。

## 群名册

QQ 没有"列出机器人加入了哪些群"的接口，`/robot/groups` 读的是 robot 自己维护的
名册：有人在群里说话就记上，机器人被移出就划掉，落盘保存。群名隔一天回查一次，因为
消息载荷里不带群名。

这活放在 robot 是因为它在补平台的缺口，而且 robot 本来就看得见全部流量——放后端的话
每个后端都要重写一遍同样的观察逻辑。

**已知缺口**：robot 停机期间机器人被移出某个群，那条 `GROUP_DEL_ROBOT` 收不到，
名册里会留个死条目。发送失败时会顺手划掉。

## 后端断开时

robot 保持 QQ 那条连接不动，事件攒在内存里，后端连回来一起补。攒的条数有上限，
超了丢最老的并在日志里记一笔——**不会假装没丢过**。

反过来，QQ 网关断了的话，robot 会发一条 `gateway.up=false`，这期间的 `call` 直接
失败而不是干等。
