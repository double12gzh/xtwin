# L3 Example: Compilable Custom Go Distribution (`xcaddy` Style)

Build your own customized single-binary XTwin distribution with private Go Hooks,
Executors, Channels, Trackers, or Forges **without forking or modifying upstream XTwin**.

## Build & Run

```bash
cd examples/plugins/sdk-custom-build
go mod tidy
CGO_ENABLED=0 go build -o ./xtwin-custom .

# Verify L3 plugins are registered automatically
./xtwin-custom plugin list --workspace /path/to/my-twin

# Run using the compiled L3 `upper` executor & `corp-compliance` hook
XTWIN_EXECUTOR_TYPE=upper ./xtwin-custom chat --workspace /path/to/my-twin "ship open source"
```
