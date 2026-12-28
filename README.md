# CPA QwenWork

<p align="center">
  <img src="internal/qwenwork/assets/icon.svg" width="84" height="84" alt="CPA QwenWork">
</p>

<p align="center">
  <strong>双区（国内 CN + 国际 Global）千问办公（QwenWork）原生 <a href="https://github.com/router-for-me/CLIProxyAPI">CLIProxyAPI v8</a> 插件</strong><br/>
  零独立容器 · CPAMP 单面板统一管理 · 全模型动态发现 · OpenAI / Anthropic 上游双协议 · 每日积分保护
</p>

---

## 核心特性

- **双区原生 OAuth 登录（PKCE `S256`）**
  - 同时注册 `qwenwork`（国内站 `gateway.qwenwork.cn`）与 `qwenwork-intl`（国际站 `gateway.qwenwork.ai`）；
  - 浏览器授权后自动轮询落盘凭证，内置**刷新互斥锁与一次性 `refresh_token` 去重**，杜绝并发刷新失效；
  - 严格 HTTPS 官方域白名单与私有/回环 IP 防 SSRF 校验。
- **完整动态模型发现（`/api/desktop/chat-modes` + 旧接口兜底）**
  - 自动发现国际站与国内站全部真实模型（如 `deepseek-flash`、`qwen3.8-flash`、`gpt-6.1-sol`、`qwen4-max`、`minimax-m4`、`glm-5.3-flash`、`kimi-k3.1-pro` 等），识别真实扣费倍率、1M 上下文与协议类型；
  - 支持**可视化模型别名映射**（例如一键将 `deepseek-flash` 暴露为 `deepseek-v4.1-flash`，上游请求与返回模型名均透明无感）；
  - 支持在模型名后附加 `@low` / `@medium` / `@high` / `@xhigh` / `@none` 控制思考档位。
- **上游双协议自动适配**
  - 自动按模型元数据选择上游通道：OpenAI 协议模型直走 `/v1/chat/completions`，原生 Anthropic 协议模型（如 `qwen4-max`、`minimax-m4`、`minimax-m3.1-flash`）自动桥接至 `/v1/messages`（同步与 SSE 流式、工具调用、Thinking 思考块全支持）；
  - 内置 2 小时 MaaS 临时票缓存与 401/403 单次自动重换票、确定性会话 UUID 复用上游 Prompt Cache、Tool Schema `$ref` 自动修复与 Kimi 工具调用补丁。
- **CPAMP 原生额度分桶 +「每日积分保护」**
  - 原生实现 `quota_provider`，在 CPAMP 面板直接展示 `daily`（每日刷新积分）、`30d`（月度/团队积分）、`longterm`（长期积分）与精确重置时间；
  - 独创**每日积分保护模式**：开启后当账号每日积分低于保留阈值时自动返回带 `Retry-After`（直至次日 `00:00` CST）的瞬时限流，保护新手 500 长期积分不被误扣；
  - 支持**账号级无缝模型降级链**（遇 429/模型不可用自动按序降级备用模型，调用方无感）。
- **嵌入式 CPAMP 多账号池总控面板（`v0.2.0`）**
  - 零外部 CDN 依赖，直接挂入 CPAMP 侧边栏 `CPA QwenWork` 菜单；
  - **全池总览看板**：实时汇总活跃/总数、国际/国内分布、全池今日剩余每日积分、长期积分储备与累计成功率；
  - **一站式多账号池管理**：自动拉取全部 QwenWork 账号（含新登账号），支持**一键刷新全池钱包积分**、面板内直接发起国际/国内 OAuth 登录并自动入库、内联修改优先级与 `proxy_url`、一键启停账号、**按账号独立覆写每日积分保护策略**（继承全局 / 仅烧每日 200 / 放开长期 500）、以及**批量 JSON 备份导出与迁移导入**；
  - 支持可视化勾选模型开关、配置模型别名映射与思考档位，热保存即生效无需重启。

## 安装与配置

### 1. 编译或下载动态库

从 [Releases](https://github.com/thelazylancer/cpa-qwenwork/releases) 下载对应架构的压缩包并解压得到动态库：

- Linux：`cpa-qwenwork-intl.so`
- macOS：`cpa-qwenwork-intl.dylib`
- Windows：`cpa-qwenwork-intl.dll`

放到 CLIProxyAPI 插件目录：

```text
<CPA 数据目录>/plugins/<goos>/<goarch>/cpa-qwenwork-intl.<ext>
```

### 2. 在 `config.yaml` 中启用

```yaml
plugins:
  enabled: true
  configs:
    cpa-qwenwork-intl:
      enabled: true
      # model_prefix: ""                # 可选前缀，留空直接暴露原始模型 ID / 别名
      # daily_credit_protection: true   # 开启每日积分保护（默认 false，可在面板随时热切换）
      # daily_credit_reserve: 1.0       # 每日积分保留阈值
      # model_aliases:
      #   deepseek-v4.1-flash: deepseek-flash
      # disabled_models:
      #   - qwen4-max
```

重启 `cli-proxy-api` 后即可在 CPAMP 面板的 **OAuth 登录** 中看到 `QwenWork (CN)` 与 `QwenWork Intl`，在侧边栏看到 **`CPA QwenWork`** 控制面板。

## 本地开发与测试

```bash
# 运行全部单元测试（含并发竞态检测）
make test

# 编译当前平台动态库
make build
```

## 运维提示

- **长上下文首字节超时**：`deepseek-flash` 等推理模型在长上下文场景下等待上游响应头常超过 45s；因 CPA 插件 ABI 不暴露响应头超时字段，建议在 CLIProxyAPI 宿主配置中保持响应头/请求超时 **`>= 180s`**。

## 致谢与免责声明

- 协议与架构参考详见 [NOTICE.md](NOTICE.md)。
- **免责声明**：本项目采用 [MIT License](LICENSE) 开源，仅供个人学习、技术交流与协议互操作研究使用。请仅使用您本人合法持有的账号并遵守上游服务条款，严禁用于商业转售或滥用。
