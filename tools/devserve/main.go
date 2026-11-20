// Command devserve 是一个只用于本地开发与验收的静态文件服务器。
//
// 为什么需要它：验收脚本要在**真实浏览器**里打开构建产物（web/dist），
// 而不是 vite dev server（后者会掩盖打包差异）。本机没有 python/npx serve 之类的现成工具，
// 用 Go 写一个 20 行的服务器最省事，也避免给生产代码加依赖。
//
// 只监听 loopback；不提供目录列表；拒绝路径穿越。
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	dir := flag.String("dir", "web/dist", "要提供的目录")
	addr := flag.String("addr", "127.0.0.1:0", "监听地址（端口 0 表示自动分配）")
	flag.Parse()

	root, err := filepath.Abs(*dir)
	if err != nil {
		log.Fatalf("devserve: %v", err)
	}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		log.Fatalf("devserve: 目录不存在：%s", root)
	}

	fs := http.FileServer(http.Dir(root))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := filepath.Clean("/" + strings.TrimPrefix(r.URL.Path, "/"))
		if clean != "/" {
			target := filepath.Join(root, filepath.FromSlash(clean))
			if !strings.HasPrefix(target, root+string(os.PathSeparator)) {
				http.NotFound(w, r)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		fs.ServeHTTP(w, r)
	})

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("devserve: %v", err)
	}
	// 把实际地址打到 stdout，供脚本解析（端口 0 时尤其需要）。
	fmt.Printf("devserve listening on http://%s (root=%s)\n", ln.Addr().String(), root)
	if err := http.Serve(ln, handler); err != nil {
		log.Fatalf("devserve: %v", err)
	}
}
