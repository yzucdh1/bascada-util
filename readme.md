# 当前平台（本机 Windows）调试运行
go run . device

$env:CGO_ENABLED="0"

# Windows（amd64）
$env:GOOS="windows"; $env:GOARCH="amd64"; go build -o dist/bascada-util-windows-amd64.exe .

# Linux（amd64）
$env:GOOS="linux";   $env:GOARCH="amd64"; go build -o dist/bascada-util-linux-amd64 .

# Linux（arm64，如 ARM 服务器）
$env:GOOS="linux";   $env:GOARCH="arm64"; go build -o dist/bascada-util-linux-arm64 .

# macOS（Intel）
$env:GOOS="darwin";  $env:GOARCH="amd64"; go build -o dist/bascada-util-macos-amd64 .

# macOS（Apple Silicon M 系列）
$env:GOOS="darwin";  $env:GOARCH="arm64"; go build -o dist/bascada-util-macos-arm64 .

# 用完清掉环境变量，避免影响后续构建
Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED