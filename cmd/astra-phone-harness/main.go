// Command astra-phone-harness 在手机（或桌面调试）上起一个 harness，
// 把 probe / machine / exec / acp 四类能力收在同一个回环端口上。
//
// 启动后打一行 `harness listening on http://127.0.0.1:PORT`，脚本据此抓地址。
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/WangYulong666/astra-agent/internal/phone"
)

func main() {
	var (
		addr     = flag.String("addr", "127.0.0.1:0", "监听地址")
		root     = flag.String("root", "", "machine 根目录（默认用户缓存目录下 astra-phone）")
		token    = flag.String("token", "", "鉴权 token；空 = 调试模式，只允许回环来源")
		proxy    = flag.String("proxy", "", "acp-proxy 路径（默认可执行文件同目录）")
		prootDir = flag.String("proot-dir", "", "proot 运行时目录（含 bin/proot 与 libexec/proot/loader）；空则用 <root>/proot")
		agent    = flag.String("agent", "acp-shell-agent", "默认 agent 命令，可含参数，按空格切分")
		version  = flag.String("version", "dev", "harness 版本号，出现在 /v1/probe 里")
	)
	flag.Parse()

	cfg := phone.Config{
		Addr:     *addr,
		Root:     *root,
		Token:    *token,
		ProxyBin: *proxy,
		ProotDir: *prootDir,
		Version:  *version,
		Logger:   log.New(os.Stderr, "astra-phone: ", log.LstdFlags),
	}
	if parts := strings.Fields(*agent); len(parts) > 0 {
		cfg.Agent = parts
	}

	srv, err := phone.New(cfg)
	if err != nil {
		log.Fatalf("启动 harness 失败: %v", err)
	}

	// 脚本（以及 App 进程）靠这一行拿地址，格式不要改。
	fmt.Printf("harness listening on %s\n", srv.URL())
	if *token == "" {
		log.Printf("警告：未设置 -token，仅接受回环地址访问")
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig

	log.Printf("收到退出信号，关闭 harness")
	if err := srv.Close(); err != nil {
		log.Printf("关闭时出错: %v", err)
	}
}
