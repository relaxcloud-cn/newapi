# 渠道额外设置说明

该配置用于设置一些额外的渠道参数，可以通过 JSON 对象进行配置。主要包含以下三个设置项：

1. force_format
    - 用于标识是否对数据进行强制格式化为 OpenAI 格式
    - 类型为布尔值，设置为 true 时启用强制格式化

2. proxy
    - 用于配置网络代理
    - 类型为字符串，支持 `http`、`https`、`socks5` 和 `socks5h` 协议
    - 保存时必须包含协议和主机；仅允许空路径或根路径 `/`，不允许 query 或 fragment
    - SOCKS 代理未填写端口时，运行时使用默认端口 `1080`

3. thinking_to_content
   - 用于标识是否将思考内容`reasoning_content`转换为`<think>`标签拼接到内容中返回
   - 类型为布尔值，设置为 true 时启用思考内容转换

--------------------------------------------------------------

## JSON 格式示例

以下是一个示例配置，启用强制格式化并设置了代理地址：

```json
{
    "force_format": true,
    "thinking_to_content": true,
    "proxy": "socks5://proxy.example:1080"
}
```

--------------------------------------------------------------

通过调整上述 JSON 配置中的值，可以灵活控制渠道的额外行为，比如是否进行格式化以及使用特定的网络代理。

## 升级兼容性

旧版本会忽略代理地址中的 path、query 和 fragment。为避免升级后中断已有渠道流量，运行时会继续剥离这些遗留后缀，并对同一代理地址每个进程记录一次不含凭证和后缀的警告。该兼容逻辑不会改写数据库；再次保存渠道时必须按上述严格规则修正代理地址。

代理连接使用 30 秒 TCP 拨号超时和 30 秒 KeepAlive；TLS 握手超时为 10 秒。这些超时同样适用于未配置渠道代理的中转请求。

## 模型上下文与输出限制探测

渠道模型列表报告的 `context_length`（或 `context_window`、vLLM 的 `max_model_len`）与 `max_output_tokens` 会保存到模型能力记录。未提供上下文限制时，后台可通过生成请求探测；输出限制仅采信上游错误中明确声明的上限。请求成功时的输入用量是已接受输入的下界，不是模型精确最大窗口，无法保证任意长对话都不会超限。

探测使用 OpenAI Chat Completions、Responses、旧版 Completions 或 Anthropic Messages 的请求和用量格式，按渠道配置选择协议，复用渠道地址、鉴权、代理及自定义路由。OpenAI 的 `prompt_tokens`、Responses 的 `input_tokens`、Anthropic 的输入及缓存输入用量分别解析。仅支持生成文本的协议；不能把 AWS SDK、订阅专用接口或图片/音频接口当作上述 HTTP 协议直接探测。

Chat 的 `max_tokens` / `max_completion_tokens` 兼容规则沿用模型适配器；Responses 使用 `input` 和 `max_output_tokens`（上下文探测至少预留 16 个输出 token）。协议和 token 参数仅在上游明确拒绝当前端点或参数时切换，同一轮后续请求沿用协商结果，429/5xx 不触发协议切换。参数覆盖若改变模型、输入、输出预算或流式设置，会停止该次测量，避免把覆盖后的请求误当作探测依据。

两种探测默认开启，可分别通过环境变量关闭：

```text
CONTEXT_LENGTH_PROBE_ENABLED=false
MAX_OUTPUT_TOKENS_PROBE_ENABLED=false
```

探测可能产生付费输入用量。上下文探测从 4096 份填充文本开始扩张，最多 1048576 份，遇到未给出精确上限的拒绝时在已接受和已拒绝的大小之间二分；填充份数不等于所有模型的 token 数。每次 HTTP 请求最多等待 60 秒。

新建渠道、修改模型路由、手动获取已保存渠道的模型列表以及上游模型更新检查会触发检查。已有 `probe` 记录的模型不会自动重测，即使记录里没有有效限制；普通名称、权重等编辑不触发重新探测。该状态在探测结束后落库，进程内另有并发去重；这不构成跨进程的 exactly-once 保证，运行途中重启或多个副本同时触发仍可能重复请求。

### 已有渠道批量触发

使用管理员面板个人访问令牌（PAT），授予 `channel:read` 和 `channel:operate`。这里使用管理 PAT，不是调用模型的 API Key。以下脚本枚举所有已启用渠道并逐一触发，不受“检测上游模型更新”开关限制：

```bash
export BASE='https://你的网关'
read -rsp '管理 PAT: ' PAT; echo
export PAT
python3 - <<'PY'
import json, os, time, urllib.request
base = os.environ['BASE'].rstrip('/')
headers = {'Authorization': 'Bearer ' + os.environ['PAT']}
def get(path):
    request = urllib.request.Request(base + path, headers=headers)
    with urllib.request.urlopen(request, timeout=120) as response:
        return json.load(response)
page = 1
while True:
    response = get(f'/api/channel/?p={page}&page_size=100&status=1&tag_mode=false')
    if not response.get('success'):
        raise SystemExit('渠道列表读取失败，请检查 PAT 权限和服务日志')
    items = response['data']['items']
    if not items:
        break
    for channel in items:
        channel_id = channel['id']
        try:
            response = get(f'/api/channel/fetch_models/{channel_id}')
            print(channel_id, '已触发检查' if response.get('success') else '模型列表失败；检查后台探测日志')
        except Exception as error:
            print(channel_id, '请求失败', type(error).__name__)
        time.sleep(2)
    page += 1
PY
unset PAT
```

接口返回不代表后台探测完成。没有模型列表接口的上游仍可探测渠道中已保存的模型。批量请求间隔只错开触发时间，不是全局探测并发上限；大量付费渠道建议分批执行。

使用实际调用模型的 API Key 查询 `/v1/models` 检查结果。同一对外模型名在调用方可路由分组内，每个字段取所有启用渠道的最小值；任一渠道该字段未知则省略该字段，模型管理中的显式管理员配置按字段优先。Magpie 刷新上游列表后读取 `context_length` 和 `max_output_tokens` 并生成 pi 的 `contextWindow` 和 `maxTokens`。已缓存的旧模型条目必须刷新后才会生效。
