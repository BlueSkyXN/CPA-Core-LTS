# Ollama Cloud

The plugin registers Ollama Cloud API key accounts with CPA. It discovers cloud model IDs through `GET /api/tags` and sends Chat Completions through CPA's OpenAI-compatible executor at `https://ollama.com/v1`.

## Add an account

Enable `cpa-provider-ollama-cloud` in a plugin-enabled Core. The [PAT provider image and bundle](../PAT_DOCKER.md) include the library. In CPA Panel, open **Auth files → Add plugin account → Ollama Cloud**, enter an [Ollama API key](https://docs.ollama.com/cloud/api), and save. Each account uses one server-side credential file. To import the file through the Management API, set `type` to `ollama-cloud`, `api_key` to the upstream key and optionally `label` to an account name.

With an OpenAI client, use CPA's base URL and client key. Use the cloud model ID shown in the catalog. Chat, streaming and function tools follow the existing CPA Chat Completions path. Applications using the native `/api/chat` protocol connect to Ollama directly.

## Check the account

Refresh the quota card to query the included and purchased balances and seven-day personal usage. Plans with session and weekly limits show their remaining percentages and reset times. Older plans may report only request counts. When the usage report is unavailable, the balance is still shown. Ollama aggregates personal usage across the user's keys. Team members share their balance. Detailed request events for this CPA instance remain available on the Usage page. [Ollama Cloud usage](https://docs.ollama.com/cloud/usage)

## Build locally

From this directory, build the plugin using `cd go && go build -buildmode=c-shared -o /path/to/plugins/cpa-provider-ollama-cloud.so .`. Use `.dylib` on macOS or `.dll` on Windows. Run `python3 test_cpa.py` on Linux or macOS to exercise the plugin, management APIs and Chat Completions against a loopback fixture.
