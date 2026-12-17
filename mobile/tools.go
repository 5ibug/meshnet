//go:build tools

// gomobile bind 要求模块依赖 golang.org/x/mobile（gobind 生成的代码会导入它）。
package mesh

import _ "golang.org/x/mobile/bind"
