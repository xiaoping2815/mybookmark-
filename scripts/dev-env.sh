# 本工作区的 Go 工具链环境（Go 未安装在系统里，使用仓库内 .toolchain）
export PATH="/home/xiaoping/work/go/bookmark/.toolchain/go/bin:$PATH"
export GOPROXY="https://goproxy.cn,direct"
export GOSUMDB="off"   # sum.golang.org 在本环境不可达
export GONOSUMDB="*"
export GOFLAGS="-mod=mod"
export GOCACHE="/home/xiaoping/work/go/bookmark/.cache/go-build"
export GOMODCACHE="/home/xiaoping/work/go/bookmark/.cache/go-mod"
