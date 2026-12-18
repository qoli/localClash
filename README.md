# localClash

Manage Mihomo through the CLI and MCP.

- [Core downloads](https://github.com/qoli/localClash/releases) · [OpenWrt installation](https://github.com/qoli/localclash-luci/releases)
- [Mihomo Smart releases](https://github.com/qoli/mihomo-smart-maintenance/releases) · update the selected core with `localclash component update mihomo`.
- CLI from source: `go run . --help`
- Standalone subscription CLI: `go run ./cmd/localclash-subscriptions --help`
- MCP from source: `go run . mcp serve`; connect to `http://127.0.0.1:8765/mcp`.
- Codex routing skill: `scripts/install-codex-skill.sh`

[MIT License](LICENSE)

## 支持 localClash

Voluntary support: USDT on Ethereum (ERC-20) to `0x932eC04e3806b6BaC0E47Ba947b55bc023105Bec` (`ronniewong.eth`).

Smart 選路觀測的收集、歷史匯入與時間查詢，見[觀測資料入口](docs/smart-observations.md)。

手動啟動 GitHub 背景探測和查看影子推薦，見[影子探索原型](docs/shadow-traffic.md)。
