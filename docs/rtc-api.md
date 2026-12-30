# RTC 应用与独立房间 API

应用通过当前语音实例创建临时房间。默认使用内建实例，不需要增加服务。房间名由服务器生成，不能作为普通频道或推流目标。即使命名空间相同，各应用也只能操作自己创建的房间。

所有时间戳为 Unix 毫秒。请求体使用 JSON，最多 4096 字节。错误返回 `{"error":"错误说明"}`。不要记录凭据、入会票或信令查询串。

## 账号管理

使用现有登录会话的 `Authorization: Bearer <登录凭据>`，仅注册账号可用。每个账号最多保留 8 个应用，过期应用可撤销。管理员也只能操作自己的应用。

| 方法 | 路径 | 成功响应 |
| --- | --- | --- |
| GET | `/api/account/rtc-apps` | 200，`{"apps":[App]}` |
| POST | `/api/account/rtc-apps` | 201，`{"app":App,"token":"<应用凭据>"}` |
| POST | `/api/account/rtc-apps/{id}/rotate` | 200，返回同创建，不延长有效期 |
| DELETE | `/api/account/rtc-apps/{id}` | 204，无正文 |

创建请求示例

```json
{"name":"示例应用","namespace":"demo-app","max_participants":2,"sources":["microphone"],"expires_in_days":30}
```

名称去除首尾空白后为 1–64 字符。命名空间为 3–32 位小写英文字母、数字或短横线。人数为 2–16，有效期为 1–365 天。来源可选 `microphone`、`camera`、`screen_share`，不得重复，省略或空数组默认仅麦克风。

App 示例

```json
{"id":"<应用 ID>","name":"示例应用","namespace":"demo-app","max_participants":2,"sources":["microphone"],"created_at":1800000000000,"expires_at":1802592000000}
```

应用凭据仅在创建和轮换的响应中展示一次，服务端只保存摘要。轮换后旧凭据和此前签发的待入会票失效，已连接的会话保持。撤销立即阻止新入会，并请求内核关闭该应用的所有房间。

## 房间管理

仅通过同源 HTTPS 调用，使用 `Authorization: Bearer <应用凭据>`。携带 Origin 时须与请求源一致。反向代理须保留 Host 并覆盖 X-Forwarded-Proto，勿允许客户端直连明文后端。应用凭据应留在调用方服务端，参与者仅接收自己的短时入会票。

### 创建与查询

`POST /api/v1/rtc/rooms`

```json
{"request_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","max_participants":2,"ttl_seconds":3600}
```

`request_id` 使用标准带短横线的 UUID。人数从 2 到应用上限，时长为 1–86400 秒，截止时间不超过应用有效期。每个账号最多同时保留 8 个未回收房间，滚动 24 小时最多登记 256 次。相同应用在 24 小时内用相同参数重试返回同一活动房间，参数冲突返回 409。已关闭的请求返回 410，重新建房请换用新 UUID。

创建和 `GET /api/v1/rtc/rooms/{id}` 均返回 200，正文示例

```json
{"id":"<房间 ID>","room":"<内核房间名>","expires_at":1800003600000}
```

`DELETE /api/v1/rtc/rooms/{id}` 关闭房间并断开参与者，成功返回 204，无正文。保留期内重复删除也返回 204。超时立即停止签票和入会，服务端每 5 秒扫描待回收房间，内核不可用时重试。切换语音实例前请先关闭原实例的房间，避免移除实例后无法回收。

### 签发入会票

`POST /api/v1/rtc/rooms/{id}/tokens`

```json
{"identity":"alice","can_publish":true,"can_subscribe":true,"sources":["microphone"]}
```

调用方为同一参与者保持稳定的房内唯一 identity，允许 1–128 位英文字母、数字、点、下划线、冒号和短横线。发布和订阅默认关闭。开启发布且省略来源时仅申请麦克风，申请的来源必须在应用授权范围内。不允许发布数据或自行修改元数据。

成功返回 200，正文示例

```json
{"engine":"livekit","url":"wss://hearth.example.com/providers/lkembed/app","room":"<内核房间名>","token":"<入会票>","identity":"alice","expires_at":1800000015000}
```

将响应中的 `url` 和 `token` 原样传给 LiveKit SDK 的 `room.connect(url, token)`，无需追加路径。使用二进制信令。入会票最长有效 15 秒，不超过房间截止时间，仅可握手一次。每个身份仅保留最新一张待入会票，待入会票总数不超过房间人数上限。入会后票据到期不影响当前连接。断线、握手失败或服务器重启后重新申请，签发和连接需到达同一 Hearth 进程。内核丢失房间时旧票不能重新建房。

### 常见错误

| 状态码 | 处理 |
| --- | --- |
| 400 | 检查字段、类型、范围及 JSON 格式 |
| 401 | 检查凭据类型、有效期、账号状态或重新申请入会票 |
| 403 | 检查同源 HTTPS、角色、人数及来源授权 |
| 404 | 资源不存在或不属于当前账号或应用 |
| 409 | 同一请求标识使用了不同参数 |
| 410 | 房间已失效 |
| 429 | 达到数量限制 |
| 503 | 内核暂不可用，稍后重试 |

跨站网页接入时，可设置 RTC_SIGNAL_ORIGIN 为单个精确的 HTTPS 来源（例如 https://app.example.org:8443，不含路径或尾斜杠），重启后生效。默认只允许同源网页。该配置仅适用于应用房间的短票握手与校验，不改变房间管理接口的同源要求。反向代理应保留 Origin，访问日志应省略信令查询参数。
