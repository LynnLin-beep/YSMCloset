//go:build tools

// Package tools 只用于在 go.mod 中钉住构建与测试所需的直接依赖。
//
// `go mod tidy` 会考虑所有构建约束（除 ignore）下的 import，因此把依赖的空白引用
// 放在 `//go:build tools` 文件里，可以在不进入实际构建产物的情况下保持 require 行存在。
// 不要在本文件写任何运行时代码。
package tools

import (
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/santhosh-tekuri/jsonschema/v6"
	_ "golang.org/x/crypto/argon2"
	_ "golang.org/x/text/cases"
	_ "golang.org/x/text/unicode/norm"
	_ "gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"
)
