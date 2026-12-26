# Notices & Acknowledgments

`cpa-qwenwork` is an independent clean-room Go implementation targeting the CLIProxyAPI v8 Plugin C ABI.

We gratefully acknowledge the following open-source projects (all MIT-licensed) whose protocol research and design ideas inspired various aspects of this plugin:

- [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) — Plugin host runtime and v8 SDK (`sdk/pluginabi`, `sdk/pluginapi`).
- [VVVVVVVILK/QwenWork2API](https://github.com/VVVVVVVILK/QwenWork2API) — Dual-region QwenWork (`qwenwork.cn` / `qwenwork.ai`) protocol research, `/api/desktop/chat-modes` discovery, multi-protocol forwarding, and upstream header alignment insights.
- [ye4241/omc-qwenwork-oauth](https://github.com/ye4241/omc-qwenwork-oauth) — Native CPA v8 OAuth / quota plugin conventions and tool schema `$ref` compatibility patterns.
- [ygq-future/cpa-workbuddy](https://github.com/ygq-future/cpa-workbuddy) — Embedded CPAMP management panel and per-account fallback strategy inspiration.
