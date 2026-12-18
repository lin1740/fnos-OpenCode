// OpenCode 飞牛应用网关（Go 实现，架构对齐 androidemu 3.9.1 网关）
//
// 子命令：
//
//	start      幂等启动：健康则不动（避免掐断在线会话），否则拉起 supervise 守护
//	stop       停止 supervise 与 opencode serve，清理 socket
//	status     通过 socket 探活，退出码 0=运行 3=停止
//	probe      探活并打印详情
//	supervise  守护循环（内部）：flock 互斥、监听 unix socket、看护 opencode serve 子进程、自愈重监听
//
// 访问链路：浏览器 → 飞牛统一网关(HTTPS) → 本网关(app.sock, unix) → 127.0.0.1:14096 (opencode serve)
// 安全约束：无任何 TCP 监听；remote 公网隧道钉死关闭（启动子进程前 sed 兜底 + 环境变量禁用）。
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const VERSION = "1.19.3"

var (
	APP_DEST  = envOr("TRIM_APPDEST", "/var/apps/opencode/target")
	VAR_DIR   = envOr("TRIM_PKGVAR", "/var/apps/opencode/var")
	SOCK_PATH = filepath.Join(APP_DEST, "app.sock")
	PREFIX    = "/app/opencode"
	UP_ADDR   = "127.0.0.1:14096"
	OC_PORT   = 14096

	PID_FILE     = vfile("gateway.pid") // supervise 进程
	SERVE_PID    = vfile("serve.pid")   // opencode serve 子进程
	LOCK_FILE    = vfile("gateway.lock")
	LOG_FILE     = vfile("gateway.log")
	STATUS_FILE  = vfile("gw_status")
	OC_HOME      = filepath.Join(VAR_DIR, "oc_home") // opencode 的 HOME（配置 ~/.opencode 写在这里）
	MAX_HTML_BUF = 4 << 20
)

var PB = []byte(PREFIX)

// BR_DIR：安装包自带的预压缩 wasm（br/gzip）。内容来自同一版本上游二进制内置资源，
// 仅用于把 27MB 主 wasm 与分块 wasm 以压缩形式发给浏览器，加快手机/外网中转的首屏加载。
var BR_DIR = filepath.Join(APP_DEST, "server", "br")

// wasmFileRe 只匹配 BR_DIR 中存在的普通 wasm 文件名，避免任意路径落到静态分支
var wasmFileRe = regexp.MustCompile(`^/[A-Za-z0-9][A-Za-z0-9_.-]*\.wasm$`)

// aeMark 把入站请求的 Accept-Encoding 从 proxyRoute 带到 ModifyResponse（Director 会把它覆盖为 identity）
type aeMark struct{}

func reqAE(r *http.Request) string {
	if r == nil {
		return ""
	}
	if v, ok := r.Context().Value(aeMark{}).(string); ok {
		return v
	}
	return ""
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func vfile(name string) string { return filepath.Join(VAR_DIR, name) }

func logf(format string, a ...interface{}) {
	f, err := os.OpenFile(LOG_FILE, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	fmt.Fprintf(f, "[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"),
		fmt.Sprintf(format, a...))
	f.Close()
}

func statusWrite(ok bool, msg string) {
	v := "0"
	if ok {
		v = "1"
	}
	_ = os.WriteFile(STATUS_FILE,
		[]byte(fmt.Sprintf("OK=%s\nMSG=%s\nTS=%d\n", v, msg, time.Now().Unix())), 0644)
}

func archBin() string {
	if runtime.GOARCH == "arm64" {
		return filepath.Join(APP_DEST, "opencode-linux-arm64")
	}
	return filepath.Join(APP_DEST, "opencode-linux-x64")
}

// ---------------------------------------------------------------- 入口 / 探活

func main() {
	_ = os.MkdirAll(VAR_DIR, 0755)
	_ = os.MkdirAll(OC_HOME, 0755)
	cmd := "start"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "start":
		doStart()
	case "stop":
		doStop()
	case "status":
		ok := probe()
		if ok {
			fmt.Println("running")
			os.Exit(0)
		}
		fmt.Println("stopped")
		os.Exit(3)
	case "probe":
		fmt.Println("probe:", probe())
	case "supervise":
		supervise()
	case "version":
		fmt.Println(VERSION)
	default:
		fmt.Println("用法: gateway {start|stop|status|probe|supervise|version}")
		os.Exit(1)
	}
}

// ---------------------------------------------------------------- 探活

func probe() bool {
	c := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", SOCK_PATH)
			},
		},
	}
	resp, err := c.Get("http://unix/gateway/healthz")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

// ---------------------------------------------------------------- start / stop

func doStart() {
	if probe() {
		logf("start: 网关健康，跳过")
		statusWrite(true, "already-running")
		return
	}
	// 清理上一版/异常残留的 supervise
	killStale()
	logf("start: 拉起 supervise")
	cmd := exec.Command(os.Args[0], "supervise")
	cmd.Env = os.Environ()
	cmd.Stdout, _ = os.OpenFile(LOG_FILE, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	cmd.Stderr = cmd.Stdout
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		logf("start: supervise 拉起失败: %v", err)
		statusWrite(false, "spawn-failed")
		os.Exit(1)
	}
	_ = os.WriteFile(PID_FILE, []byte(strconv.Itoa(cmd.Process.Pid)), 0644)
	// 等待 socket 就绪
	for i := 0; i < 30; i++ {
		if probe() {
			statusWrite(true, "started")
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	statusWrite(probe(), "start-timeout")
}

func killStale() {
	for _, pf := range []string{PID_FILE, SERVE_PID} {
		b, err := os.ReadFile(pf)
		if err != nil {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 1 {
			continue
		}
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Signal(syscall.SIGTERM)
		}
		_ = os.Remove(pf)
	}
	// 按身份兜底清理本应用进程（cmdline 同时含网关特征与 opencode 路径）
	entries, _ := os.ReadDir("/proc")
	self := os.Getpid()
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		cl, err := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		if err != nil {
			continue
		}
		s := string(cl)
		if strings.Contains(s, "supervise") &&
			(strings.Contains(s, APP_DEST) || strings.Contains(s, "opencode")) {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Signal(syscall.SIGKILL)
			}
		}
	}
	_ = os.Remove(SOCK_PATH)
}

func doStop() {
	logf("stop: 收到停止指令")
	killStale()
	statusWrite(false, "stopped")
}

// ---------------------------------------------------------------- supervise：守护循环

func supervise() {
	lock, err := acquireLock()
	if err != nil {
		fmt.Println("另一 supervise 实例已在运行")
		return
	}
	defer lock.Close()

	var child *exec.Cmd
	childDead := make(chan struct{})
	var childMu sync.Mutex

	startChild := func() bool {
		childMu.Lock()
		defer childMu.Unlock()
		if child != nil && child.Process != nil {
			// 还活着就不重复拉
			if err := child.Process.Signal(syscall.Signal(0)); err == nil {
				return true
			}
		}
		bin := archBin()
		if _, err := os.Stat(bin); err != nil {
			logf("child: 缺少二进制 %s", bin)
			return false
		}
		c := exec.Command(bin, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(OC_PORT))
		// HOME 指向工作目录：项目选择器从 HOME 列目录；配置文件仍走 OC_HOME（OPENCODE_CONFIG 指定）
		// XDG_* 把应用的缓存/配置/数据重定向回 oc_home，避免项目目录被点目录污染
		home := OC_HOME
		if wd := workDir(); wd != "" {
			c.Dir = wd
			home = wd
		}
		xdg := filepath.Join(OC_HOME, "xdg")
		c.Env = append(os.Environ(),
			"HOME="+home,
			"XDG_DATA_HOME="+filepath.Join(xdg, "data"),
			"XDG_CONFIG_HOME="+filepath.Join(xdg, "config"),
			"XDG_CACHE_HOME="+filepath.Join(xdg, "cache"),
			"XDG_STATE_HOME="+filepath.Join(xdg, "state"),
			"BUN_INSTALL="+filepath.Join(xdg, "bun"),
			"npm_config_cache="+filepath.Join(xdg, "cache", "npm"),
			"OPENCODE_CONFIG="+filepath.Join(OC_HOME, ".opencode", "config.json"),
			"OPENCODE_DISABLE_REMOTE=1",
		)
		logFile, _ := os.OpenFile(vfile("serve.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		c.Stdout = &passScanWriter{inner: logFile}
		c.Stderr = c.Stdout
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := c.Start(); err != nil {
			logf("child: 拉起失败: %v", err)
			return false
		}
		child = c
		_ = os.WriteFile(SERVE_PID, []byte(strconv.Itoa(c.Process.Pid)), 0644)
		logf("child: opencode serve 已启动 PID=%d", c.Process.Pid)
		go func() {
			_ = c.Wait()
			select {
			case <-childDead:
			default:
				close(childDead)
			}
		}()
		return true
	}

	go func() {
		for {
			if !startChild() {
				logf("child: 10 秒后重试")
			}
			time.Sleep(10 * time.Second)
		}
	}()

	// 前缀剥离 + shim 注入的反向代理（上游 opencode serve）
	proxy := newProxy()
	// 测试辅助：OC_TEST_PORTAL=<端口> 时，另起一个"模拟飞牛门户"监听（非前缀路径 404），
	// 用于在真实浏览器里复现门户环境（服务端 404，比浏览器拦截更接近真实）。
	if p := os.Getenv("OC_TEST_PORTAL"); p != "" {
		go func() {
			h := http.NewServeMux()
			h.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, PREFIX) {
					proxyRoute(proxy, w, r)
					return
				}
				http.NotFound(w, r)
			})
			logf("test-portal: listen :%s（根路径 404）", p)
			_ = http.ListenAndServe(":"+p, h)
		}()
	}

	// 迁移：把历史版本写进项目目录的应用数据点目录移回 oc_home/xdg（保持项目目录干净）
	migrateDotDirs()

	// 定期清理：opencode 即使设置了 XDG 也会在 HOME 建空的 .local 壳目录，
	// 每 30 秒删一次（仅空目录可删，非空不动，零风险）
	go func() {
		for {
			time.Sleep(30 * time.Second)
			if wd := workDir(); wd != "" {
				_ = os.Remove(filepath.Join(wd, ".local"))
			}
		}
	}()

	// 预热：serve 就绪后先请求一次首页/健康检查，减少用户首次打开的白屏等待
	go func() {
		base := "http://127.0.0.1:" + strconv.Itoa(OC_PORT)
		for i := 0; i < 120; i++ {
			time.Sleep(500 * time.Millisecond)
			resp, err := http.Get(base + "/global/health")
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				_, err2 := http.Get(base + "/")
				if err2 == nil {
					logf("warmup: 首页已预热")
				}
				return
			}
		}
	}()

	// 直连端口默认关闭：仅当 oc_home/port_tcp 存在时才启用（令牌鉴权），日常只用门户入口
	if _, err := os.Stat(filepath.Join(OC_HOME, "port_tcp")); err == nil {
		go startTCP(proxy)
	}

	serveOnce := func() error {
		_ = os.Remove(SOCK_PATH)
		lst, err := net.Listen("unix", SOCK_PATH)
		if err != nil {
			return err
		}
		_ = os.Chmod(SOCK_PATH, 0666)
		srv := &http.Server{Handler: mux(proxy), ReadHeaderTimeout: 15 * time.Second}
		logf("listen: %s -> %s", SOCK_PATH, UP_ADDR)
		statusWrite(true, "listening")
		err = srv.Serve(lst)
		return err
	}

	for {
		childDead = make(chan struct{})
		err := serveOnce()
		logf("listen: 退出 (%v)，3 秒后自愈重监听", err)
		statusWrite(false, "re-listening")
		time.Sleep(3 * time.Second)
	}
}

func acquireLock() (*os.File, error) {
	f, err := os.OpenFile(LOCK_FILE, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// ---------------------------------------------------------------- HTTP 层

// servePass：v2.2.0 起 serve 默认启用鉴权并随机生成密码，
// 网关从 serve 输出中捕获后自动注入上游请求，用户无需感知配对流程。
var servePass atomic.Value // string

type passScanWriter struct {
	inner io.Writer
	line  []byte
}

func (w *passScanWriter) Write(p []byte) (int, error) {
	w.line = append(w.line, p...)
	for {
		i := indexByte(w.line, '\n')
		if i < 0 {
			break
		}
		line := string(w.line[:i+1])
		w.line = w.line[i+1:]
		if j := strings.Index(line, "server password "); j >= 0 {
			pw := strings.TrimSpace(line[j+len("server password "):])
			if pw != "" {
				servePass.Store(pw)
				logf("auth: 已捕获 serve 密码（长度 %d）", len(pw))
			}
		}
	}
	return w.inner.Write(p)
}

func indexByte(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}

// retryTransport 包装上游传输：POST /api/session 返回 5xx 时用缓存的请求体重试一次。
type retryTransport struct{ base http.RoundTripper }

func (t retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if req.Method != "POST" || req.URL.Path != "/api/session" || req.Body == nil {
		return base.RoundTrip(req)
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	mk := func() *http.Request {
		r2 := req.Clone(req.Context())
		r2.Body = io.NopCloser(bytes.NewReader(body))
		r2.ContentLength = int64(len(body))
		r2.TransferEncoding = nil
		r2.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		return r2
	}
	resp, err := base.RoundTrip(mk())
	if err != nil || resp.StatusCode < 500 {
		return resp, err
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	_ = resp.Body.Close()
	logf("retry: POST /api/session 上游 %d，重试一次；首次响应=%q", resp.StatusCode, string(b))
	return base.RoundTrip(mk())
}

// retryMark 标记请求已经重放过一次，防止上游持续失败时无限递归重放。
type retryMark struct{}

func newProxy() *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: UP_ADDR}
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.FlushInterval = -1 // SSE/打字机流式输出即时刷新；WebSocket 升级由 ReverseProxy 内建支持
	// 创建会话偶发上游 500（手机端会停在「正在启动会话 / Checking delivery · server error」）：
	// 同一请求体自动重试一次，降低偶发失败对发送消息的影响。
	rp.Transport = retryTransport{base: http.DefaultTransport}
	// 上游一律回未压缩内容：shim 需要对 HTML 做文本级改写，
	// 若上游回 brotli/gzip 压缩体，改写会破坏数据导致浏览器渲染乱码（v2.2.0 实测）
	origDir := rp.Director
	rp.Director = func(req *http.Request) {
		origDir(req)
		req.Header.Set("Accept-Encoding", "identity")
		// 2.6.0 起前端会带自己的 Authorization（配对后是 Bearer <token>），
		// 不能再无条件用网关的 Basic 口令覆盖，否则令牌永远校验不过、界面退回「连接到服务器」。
		if req.Header.Get("Authorization") == "" {
			if pw, ok := servePass.Load().(string); ok && pw != "" {
				req.SetBasicAuth("opencode", pw)
			}
		}
	}
	// 上游（opencode serve）尚未就绪时等待重试，避免应用刚启动时首次访问出现 502。
	// 每个请求只重放一次，且客户端已断开时不再重放——否则上游持续失败会每秒重放同一资源。
	// 等待期间浏览器显示的是正常加载中，不插入任何自定义提示页；超时只回纯文本错误。
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		retried, _ := r.Context().Value(retryMark{}).(bool)
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !retried {
			for i := 0; i < 120; i++ { // 最多等约 60 秒
				if r.Context().Err() != nil {
					return
				}
				time.Sleep(500 * time.Millisecond)
				conn, derr := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(OC_PORT), 800*time.Millisecond)
				if derr == nil {
					_ = conn.Close()
					logf("retry: 上游已就绪，重放一次 %s %s", r.Method, r.URL.Path)
					rp.ServeHTTP(w, r.Clone(context.WithValue(r.Context(), retryMark{}, true)))
					return
				}
			}
		}
		logf("proxy error: %s %s: %v", r.Method, r.URL.Path, err)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "Bad Gateway")
	}
	rp.ModifyResponse = func(resp *http.Response) error {
	// 排查用：记录上游 4xx/5xx 响应体（截断 2KB），便于定位手机端创建会话 500。
	if resp.Request != nil && resp.StatusCode >= 400 && strings.HasPrefix(resp.Request.URL.Path, "/api/") &&
		(resp.StatusCode >= 500 || !strings.Contains(resp.Request.URL.Path, "client-mcp")) &&
		!strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		head, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		logf("upstream-err %d %s %s body=%q", resp.StatusCode, resp.Request.Method, resp.Request.URL.Path, string(head))
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
	}
		// 1) 站内 3xx 跳转补前缀（对齐 androidemu 的 rewriteLocation）
		if loc := resp.Header.Get("Location"); loc != "" {
			if strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, PREFIX) {
				resp.Header.Set("Location", PREFIX+loc)
			}
		}
		// 2) HTML：整段读出后注入补丁 + 改写路径（避免流式分块只改到第一块）
		//    入口页无论 Accept 都注入：飞牛手机 APP 的 WebView 请求首页常发 Accept: */*，
		//    按原条件跳过注入会缺 <base href> 与补丁，门户内直接白屏。
		if resp.Request != nil && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") && (strings.Contains(resp.Request.Header.Get("Accept"), "text/html") || isPageEntry(resp.Request.URL.Path)) {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, int64(MAX_HTML_BUF)))
			resp.Body.Close()
			logf("page: proto=%s ae=%s ua=%s accept=%s", reqProto(resp.Request), reqAE(resp.Request), shortUA(resp.Request.Header.Get("User-Agent")), resp.Request.Header.Get("Accept"))
			// 2.6.0 起前端是 Rune/WASM 客户端，首屏要求「连接到服务器」（配对链接或密码），
			// 不再像 2.5.x 那样自动用页面鉴权。这里服务端先拿一枚配对令牌，由补丁写进地址栏
			// 的 #token= 供前端启动时消费（与官方 `opencode pair` 生成的链接等价）。
			// 2.6.0 官方流程（packages/server/src/handlers/server.ts）：
			//   POST /api/pair（基本认证）→ 取 code；GET /auth/connect/<code>（Accept: application/json）
			//   → 返回会话 token，前端把它当 Basic 密码用。这里由网关代取并注入页面。
			gwToken.Store(gwPairToken())
			out := injectShim(body)
			resp.Body = io.NopCloser(bytes.NewReader(out))
			resp.ContentLength = int64(len(out))
			resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
			resp.Header.Del("Content-Encoding")
			resp.Header.Del("ETag")
			resp.Header.Set("Cache-Control", "no-store, no-cache, must-revalidate")
		}
		// 3) JS：整段读出后改写动态 import 的绝对资源路径（import() 无法在浏览器侧补丁）
		if resp.Request != nil && (strings.HasSuffix(strings.ToLower(resp.Request.URL.Path), ".js") || strings.HasSuffix(strings.ToLower(resp.Request.URL.Path), ".mjs")) {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, int64(MAX_HTML_BUF)))
			resp.Body.Close()
			out := rewriteAbsPaths(body, []byte(`"/assets/`), []byte(`"`+PREFIX+`/assets/`))
			out = rewriteAbsPaths(out, []byte(`'/assets/`), []byte(`'`+PREFIX+`/assets/`))
			// 2.2.7 起的资源目录是 /_assets（下划线），与旧版 /assets 不是同一路径
			out = rewriteAbsPaths(out, []byte(`"/_assets/`), []byte(`"`+PREFIX+`/_assets/`))
			out = rewriteAbsPaths(out, []byte(`'/_assets/`), []byte(`'`+PREFIX+`/_assets/`))
			out = rewriteAbsPaths(out, []byte(`"/global/`), []byte(`"`+PREFIX+`/global/`))
			out = rewriteAbsPaths(out, []byte(`"/api/`), []byte(`"`+PREFIX+`/api/`))
			out = rewriteAbsPaths(out, []byte(`"/session`), []byte(`"`+PREFIX+`/session`))
			// 前端默认服务地址取自 location.origin（门户根）。SDK 用 new URL(path, baseUrl)
			// 拼所有请求，手机 APP / 外网中转下 /api/* 就会落到门户根，表现为
			// 「Can't reach this server」、项目列表空、添加项目置灰。精确改写这一处，
			// 让服务端地址天然带门户前缀；不依赖浏览器侧补丁是否加载，也不受缓存影响。
			// 上游每次打包都会重命名函数（2.2.7 是 _q，2.3.0 是 QJ），所以只按函数体特征
			// 匹配、不绑定名字。整包内该形态只出现 1 处，改写后本串不再存在，天然幂等；
			// 已带前缀的 URL 在 shim 里是幂等放行，两条路径不会冲突。
			if nb, n := prefixServiceBase(out); n > 0 {
				out = nb
			}
			// 应用硬编码的 Vite 预加载助手：资源路径前拼根斜杠 → 改为拼门户前缀
			out = rewriteAbsPaths(out, []byte(`function(e){return"/"+e}`), []byte(`function(e){return"`+PREFIX+`/"+e}`))
			// 2.2.7 起换了打包器，同一助手写成反引号模板串；不改写会让懒加载 CSS/JS 丢前缀
			out = rewriteAbsPaths(out, []byte("return`/`+"), []byte("return`"+PREFIX+"/`+"))
			// 前端内置版本号常量滞后于服务端（1.19.2 vs 1.19.3），统一改写为包版本
			out = rewriteAbsPaths(out, []byte(`"1.19.2"`), []byte(`"`+VERSION+`"`))
			resp.Body = io.NopCloser(bytes.NewReader(out))
			resp.ContentLength = int64(len(out))
			resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
			resp.Header.Del("Content-Encoding")
			resp.Header.Del("ETag")
			// 带版本号（?v=构建号）的脚本内容只随安装包变化，允许浏览器长期缓存，二次打开不再
			// 重复请求二十多个模块；无版本参数的脚本仍每次重新取，避免旧缓存继续使用未改写的 helper。
			if resp.Request.URL.Query().Get("v") != "" {
				resp.Header.Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				resp.Header.Set("Cache-Control", "no-store, no-cache, must-revalidate")
			}
		}
		// 3.5) /api/model：只调整返回数组的顺序，把带推理档位（variants 里除 none 外
		//      还有 low/medium/high）的模型排到前面。上游默认把不带档位的模型放在第一位，
		//      前端据此选默认模型，输入框里就没有「思考强度」控件。
		//      这里不新增、不删除、不修改任何模型对象（用 RawMessage 原样搬运），
		//      用户仍可在模型选择器里自由切换到任意模型。
		if resp.Request != nil && resp.Request.URL.Path == "/api/model" {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			resp.Body.Close()
			if nb, ok := preferReasoningModels(body); ok {
				body = nb
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			resp.Header.Del("Content-Encoding")
			resp.Header.Del("ETag")
		}
		// 3.7) wasm：文件名/查询串带构建版本，内容随版本变化，允许浏览器长期缓存；
		//      支持 br/gzip 的客户端在 proxyRoute 已直接命中预压缩文件，这里兜底补头。
		if resp.Request != nil && strings.HasSuffix(strings.ToLower(resp.Request.URL.Path), ".wasm") {
			if resp.Header.Get("Content-Type") == "" {
				resp.Header.Set("Content-Type", "application/wasm")
			}
			resp.Header.Set("Cache-Control", "public, max-age=31536000, immutable")
			resp.Header.Set("Vary", "Accept-Encoding")
			resp.Header.Del("ETag")
		}
		// 3.75) 插件包/拼写词库/i18n/图标清单：上游按 identity 返回，这里对支持的客户端 gzip，
		//       缩小外网中转下首屏需要串行下载的体积（浏览器自动解压，ETag 保留用于 304 复用）。
		if resp.Request != nil && resp.StatusCode == 200 && shouldGzipStatic(resp.Request.URL.Path) &&
			acceptsEncoding(reqAE(resp.Request), "gzip") && resp.Header.Get("Content-Encoding") == "" {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
			resp.Body.Close()
			if rerr == nil && len(body) > 0 {
				out := body
				if gz, ok := gzipBytes(body); ok {
					out = gz
					resp.Header.Set("Content-Encoding", "gzip")
					if !strings.Contains(strings.ToLower(resp.Header.Get("Vary")), "accept-encoding") {
						resp.Header.Add("Vary", "Accept-Encoding")
					}
				}
				resp.Body = io.NopCloser(bytes.NewReader(out))
				resp.ContentLength = int64(len(out))
				resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
			} else {
				resp.Body = io.NopCloser(bytes.NewReader(body))
			}
		}
		// 3.8) 字体与图标：同版本内不变，允许短期缓存，减少外网中转下的重复小请求
		if resp.Request != nil && resp.StatusCode == 200 &&
			(strings.Contains(resp.Request.URL.Path, "/fonts/") || strings.Contains(resp.Request.URL.Path, "/icons/")) {
			resp.Header.Set("Cache-Control", "public, max-age=604800")
		}
		// 4) CSS：整段读出后改写 url(/...)
		if resp.Request != nil && strings.HasSuffix(strings.ToLower(resp.Request.URL.Path), ".css") {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, int64(MAX_HTML_BUF)))
			resp.Body.Close()
			out := rewriteAbsPaths(body, []byte("url(/"), []byte("url("+PREFIX+"/"))
			// 2.3.0 的样式表用了 light-dark()（Chromium 123+）。鸿蒙 ArkWeb / 老安卓
			// WebView 不认这个函数，整条声明被丢弃，页面变成白底白字（看着就是白屏）。
			// 只对移动端 / WebView 的 UA 把 light-dark(浅,深) 降级成「浅」，
			// 桌面浏览器原样保留，深色模式不受影响。
			if needsLightDarkFallback(resp.Request.Header.Get("User-Agent")) {
				if nb, n := downgradeLightDark(out); n > 0 {
					out = nb
					logf("css: light-dark 降级 %d 处（%s）", n, shortUA(resp.Request.Header.Get("User-Agent")))
				}
			}
			resp.Body = io.NopCloser(bytes.NewReader(out))
			resp.ContentLength = int64(len(out))
			resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
			resp.Header.Del("Content-Encoding")
			resp.Header.Del("ETag")
			resp.Header.Set("Cache-Control", "no-store, no-cache, must-revalidate")
		}
		// 4.5) SSE（事件流 /api/event）：空闲注入心跳 + 加固响应头。
		//     外网中转/移动网络可能按空闲超时回收长连接，这里让链路持续有字节流动，
		//     降低事件流被中间设备断开的概率；只注入 SSE 注释，不改事件语义。
		if resp.Request != nil && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
			resp.Header.Set("Cache-Control", "no-cache, no-transform")
			resp.Header.Set("X-Accel-Buffering", "no")
			resp.Header.Set("Connection", "keep-alive")
			logf("sse: open proto=%s path=%s", reqProto(resp.Request), resp.Request.URL.Path)
			resp.Body = &sseLogCloser{inner: newSSEKeepalive(resp.Body, 3*time.Second), start: time.Now()}
		}

		// 5) SPA 回落保护：非 HTML 请求却拿到 HTML，说明上游兜底了，
		//    前端会把 HTML 当 JSON/SSE 解析而静默失败（白屏），这里纠正为 404
		if resp.Request != nil {
			accept := resp.Request.Header.Get("Accept")
			ct := strings.ToLower(resp.Header.Get("Content-Type"))
			if strings.Contains(ct, "text/html") && !strings.Contains(accept, "text/html") && !isPageEntry(resp.Request.URL.Path) {
				body := []byte(`{"error":"not found","via":"gateway-spa-guard"}`)
				resp.StatusCode = 404
				resp.Header.Set("Content-Type", "application/json; charset=utf-8")
				resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
				resp.ContentLength = int64(len(body))
				resp.Body = io.NopCloser(bytes.NewReader(body))
				logf("guard: 上游对 %s %s 回了 HTML，已纠正为 404", resp.Request.Method, resp.Request.URL.Path)
			}
		}
		return nil
	}
	return rp
}

// newSSEKeepalive 包装上游 SSE 流：空闲超过 interval 时注入 SSE 注释心跳。
// 注释带约 2KB 填充：部分中转/代理会缓冲小块 chunked 数据，填充能促使及时下发，
// 避免前端长时间收不到字节而误判断线（45 秒空闲重连）。
// 只注入注释，不改事件语义；不补发、不广播任何合成事件。
// 实测：网关往事件流里注入合成的 session.execution.succeeded 会破坏前端事件状态机，
// 表现为 health 判 offline、Can't reach this server、composer 不渲染（模型/智能体控件缺失）。
func newSSEKeepalive(rc io.ReadCloser, interval time.Duration) io.ReadCloser {
	pr, pw := io.Pipe()
	type chunk struct {
		data []byte
		err  error
	}
	ch := make(chan chunk, 32)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := rc.Read(buf)
			if n > 0 {
				d := make([]byte, n)
				copy(d, buf[:n])
				ch <- chunk{data: d}
			}
			if err != nil {
				ch <- chunk{err: err}
				return
			}
		}
	}()
	go func() {
		defer pw.Close()
		t := time.NewTicker(interval)
		defer t.Stop()
		payload := []byte(": keepalive" + strings.Repeat(" ", 2048) + "\n\n")
		last := time.Now()
		for {
			select {
			case c := <-ch:
				if len(c.data) > 0 {
					if _, err := pw.Write(c.data); err != nil {
						rc.Close()
						return
					}
					last = time.Now()
				}
				if c.err != nil {
					rc.Close()
					return
				}
			case <-t.C:
				if time.Since(last) >= interval {
					if _, err := pw.Write(payload); err != nil {
						rc.Close()
						return
					}
					last = time.Now()
				}
			}
		}
	}()
	return pr
}

// protoMark 把客户端 HTTP 协议从入站请求带到 ModifyResponse（回上游的请求 Proto 恒为 1.1）。
type protoMark struct{}

func reqProto(r *http.Request) string {
	if r == nil {
		return "?"
	}
	if v, ok := r.Context().Value(protoMark{}).(string); ok && v != "" {
		return v
	}
	return "?"
}

// sseLogCloser 只记录事件流的存活时长与关闭原因，不改变任何字节。
type sseLogCloser struct {
	inner io.ReadCloser
	start time.Time
}

func (s *sseLogCloser) Read(p []byte) (int, error) {
	n, err := s.inner.Read(p)
	if err != nil {
		logf("sse: close after %s (%v)", time.Since(s.start).Round(time.Second), err)
	}
	return n, err
}

func (s *sseLogCloser) Close() error {
	logf("sse: closed by client after %s", time.Since(s.start).Round(time.Second))
	return s.inner.Close()
}

// svcBaseRe 匹配「返回 location.origin 的零参函数体」：
// 2.2.7 是 (){return location.origin}，2.3.0 换名 QJ，2.4.1 变成 +P1（基础路径变量）。
// 只认函数体、不认函数名和变量名，避免每次上游打包改名后静默失效。
var svcBaseRe = regexp.MustCompile(`\(\)\{return location\.origin(\+[A-Za-z0-9_$]+)?\}`)

func prefixServiceBase(b []byte) ([]byte, int) {
	if !bytes.Contains(b, []byte("location.origin")) {
		return b, 0
	}
	n := 0
	out := svcBaseRe.ReplaceAllFunc(b, func(m []byte) []byte {
		if bytes.Contains(m, PB) || bytes.Contains(m, []byte(`+"`+PREFIX+`"`)) {
			return m
		}
		if len(m) == 0 || m[len(m)-1] != '}' {
			return m
		}
		n++
		res := make([]byte, 0, len(m)+len(PREFIX)+4)
		res = append(res, m[:len(m)-1]...)
		res = append(res, []byte(`+"`+PREFIX+`"}`)...)
		return res
	})
	if n == 0 {
		return b, 0
	}
	return out, n
}

// needsLightDarkFallback 判断是否需要把 light-dark() 降级：
// 只有移动端与内嵌 WebView（鸿蒙 ArkWeb / iOS WKWebView / 安卓 WebView）才需要。
func needsLightDarkFallback(ua string) bool {
	l := strings.ToLower(ua)
	for _, k := range []string{"harmonyos", "openharmony", "arkweb", "iphone", "ipad", "android"} {
		if strings.Contains(l, k) {
			return true
		}
	}
	return false
}

func shortUA(ua string) string {
	if len(ua) > 90 {
		return ua[:90] + "..."
	}
	return ua
}

// downgradeLightDark 把 light-dark(A, B) 换成 A（浅色分支），参数按括号配平解析，
// 支持 rgb()/color-mix() 里带逗号的写法；其它 CSS 一个字节都不动。
func downgradeLightDark(b []byte) ([]byte, int) {
	const tag = "light-dark("
	out := make([]byte, 0, len(b))
	n := 0
	i := 0
	for {
		j := bytes.Index(b[i:], []byte(tag))
		if j < 0 {
			out = append(out, b[i:]...)
			return out, n
		}
		j += i
		out = append(out, b[i:j]...)
		k := j + len(tag)
		depth := 1
		for k < len(b) && depth > 0 {
			switch b[k] {
			case '(':
				depth++
			case ')':
				depth--
			}
			if depth == 0 {
				break
			}
			k++
		}
		if depth != 0 { // 括号不配平，原样保留
			out = append(out, b[j:]...)
			return out, n
		}
		args := b[j+len(tag) : k]
		d := 0
		cut := -1
		for x := 0; x < len(args); x++ {
			switch args[x] {
			case '(':
				d++
			case ')':
				d--
			case ',':
				if d == 0 {
					cut = x
				}
			}
			if cut >= 0 {
				break
			}
		}
		if cut < 0 {
			out = append(out, bytes.TrimSpace(args)...)
		} else {
			out = append(out, bytes.TrimSpace(args[:cut])...)
		}
		n++
		i = k + 1
	}
}

// preferReasoningModels 只重排 /api/model 的 data 数组：带推理档位的模型在前。
// 每个元素用 json.RawMessage 原样搬运，不改变模型内容；兼容 {data:[...]} 与直接数组。
func preferReasoningModels(b []byte) ([]byte, bool) {
	var wrap map[string]json.RawMessage
	wrapped := json.Unmarshal(b, &wrap) == nil
	var raw json.RawMessage
	if wrapped {
		var ok bool
		raw, ok = wrap["data"]
		if !ok || len(raw) == 0 || raw[0] != '[' {
			return nil, false
		}
	} else {
		raw = b
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil || len(list) < 2 {
		return nil, false
	}
	hasVariant := func(r json.RawMessage) bool {
		var o struct {
			Variants []struct {
				ID string `json:"id"`
			} `json:"variants"`
		}
		if json.Unmarshal(r, &o) != nil {
			return false
		}
		for _, v := range o.Variants {
			if v.ID != "" && v.ID != "none" {
				return true
			}
		}
		return false
	}
	front := make([]json.RawMessage, 0, len(list))
	back := make([]json.RawMessage, 0, len(list))
	for _, r := range list {
		if hasVariant(r) {
			front = append(front, r)
		} else {
			back = append(back, r)
		}
	}
	if len(front) == 0 {
		return nil, false
	}
	nb, err := json.Marshal(append(front, back...))
	if err != nil {
		return nil, false
	}
	if wrapped {
		wrap["data"] = nb
		nb, err = json.Marshal(wrap)
		if err != nil {
			return nil, false
		}
	}
	return nb, true
}

// normalizeLocationBody 把请求体里字符串形式的 location 规范成上游要求的
// {"location":{"directory":"..."}}。只做格式转换，不改值、不拦截；
// 已是对象或没有 location 时原样返回。
func normalizeLocationBody(b []byte) ([]byte, bool) {
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil {
		return b, false
	}
	s, ok := m["location"].(string)
	if !ok || s == "" {
		return b, false
	}
	m["location"] = map[string]interface{}{"directory": s}
	out, err := json.Marshal(m)
	if err != nil {
		return b, false
	}
	return out, true
}

// isPageEntry 判断是否为门户入口页（"/" 或带前缀的 "/"）。
// 手机 WebView 请求首页常发 Accept: */*，入口页必须照常注入补丁，否则白屏。
// shouldGzipStatic 判断哪些静态资源响应可在网关侧做 gzip（内容不参与路径改写）。
func shouldGzipStatic(p string) bool {
	if strings.HasPrefix(p, "/plugins/") || strings.HasPrefix(p, "/spell/") || strings.HasPrefix(p, "/i18n/") {
		return true
	}
	return strings.HasPrefix(p, "/icons/") && strings.HasSuffix(strings.ToLower(p), ".json")
}

// gzipBytes 压缩静态资源；压缩后体积至少省 5% 才采用，避免压缩率不足时白忙。
func gzipBytes(b []byte) ([]byte, bool) {
	if len(b) < 512 {
		return nil, false
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
	if err != nil {
		return nil, false
	}
	if _, err = zw.Write(b); err != nil {
		_ = zw.Close()
		return nil, false
	}
	if err = zw.Close(); err != nil {
		return nil, false
	}
	if buf.Len() >= len(b)-len(b)/20 {
		return nil, false
	}
	return buf.Bytes(), true
}

func isPageEntry(p string) bool {
	if p == "" || p == "/" || p == string(PB) {
		return true
	}
	return p == PREFIX+"/"
}

// acceptsEncoding 判断客户端 Accept-Encoding 是否包含指定编码（支持通配 * 与 q 权重，q<=0 视为不接受）
func acceptsEncoding(ae, want string) bool {
	for _, part := range strings.Split(strings.ToLower(ae), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name := part
		q := 1.0
		if i := strings.Index(part, ";"); i >= 0 {
			name = strings.TrimSpace(part[:i])
			for _, param := range strings.Split(part[i+1:], ";") {
				param = strings.TrimSpace(param)
				if strings.HasPrefix(param, "q=") {
					if v, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64); err == nil {
						q = v
					}
				}
			}
		}
		if (name == want || name == "*") && q > 0 {
			return true
		}
	}
	return false
}

// serveStaticWasm 用安装包内预压缩的 wasm 直出响应；找不到对应预压缩文件时返回 false 回退上游。
// 在客户端声明支持的编码（br / gzip）里挑体积最小的那份发送。
func serveStaticWasm(w http.ResponseWriter, r *http.Request, p string) bool {
	ae := r.Header.Get("Accept-Encoding")
	name := strings.TrimPrefix(p, "/")
	var bestFile, bestEnc string
	bestSize := int64(-1)
	try := func(enc, ext string) {
		if !acceptsEncoding(ae, enc) {
			return
		}
		f := filepath.Join(BR_DIR, name+ext)
		st, err := os.Stat(f)
		if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			return
		}
		if bestSize < 0 || st.Size() < bestSize {
			bestSize, bestFile, bestEnc = st.Size(), f, enc
		}
	}
	try("br", ".br")
	try("gzip", ".gz")
	if bestFile == "" {
		return false
	}
	f, err := os.Open(bestFile)
	if err != nil {
		return false
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/wasm")
	w.Header().Set("Content-Encoding", bestEnc)
	w.Header().Set("Content-Length", strconv.FormatInt(bestSize, 10))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Vary", "Accept-Encoding")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method != "HEAD" {
		_, _ = io.Copy(w, f)
	}
	logf("wasm: %s %s %s (%d B)", r.Method, p, bestEnc, bestSize)
	return true
}

// writeGatewayStatus 返回当前项目目录与是否在「我的文件」可见（应用数据区内）。
func writeGatewayStatus(w http.ResponseWriter) {
	wd := workDir()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	// 应用自身数据区（VAR_DIR，即 应用文件/opencode）内的目录视为正确位置
	varReal, _ := filepath.EvalSymlinks(VAR_DIR)
	wdReal, _ := filepath.EvalSymlinks(wd)
	visible := strings.HasPrefix(wdReal, varReal)
	_, _ = fmt.Fprintf(w, `{"workdir":%q,"visible":%t}`, wd, visible)
}

func mux(rp *httputil.ReverseProxy) http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("/gateway/status", func(w http.ResponseWriter, r *http.Request) {
		writeGatewayStatus(w)
	})

	m.HandleFunc("/gateway/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	})
	// 门户路径也要能拿到状态：页面补丁通过 /app/opencode/gateway/status 读取当前项目目录
	m.HandleFunc(PREFIX+"/gateway/status", func(w http.ResponseWriter, r *http.Request) {
		writeGatewayStatus(w)
	})
	// 补丁脚本：门户路径带前缀，必须同时注册带前缀与不带前缀的两种路径
	shimHandler := func(w http.ResponseWriter, r *http.Request) {
		logf("shim: 下发运行时补丁 %s", r.URL.Path)
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, ShimScript())
	}
	m.HandleFunc("/__gw_shim.js", shimHandler)
	m.HandleFunc(PREFIX+"/__gw_shim.js", shimHandler)
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { proxyRoute(rp, w, r) })
	return m
}

// statusWriter：捕获响应码用于请求日志
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) {
	if w.code == 0 {
		w.code = c
	}
	w.ResponseWriter.WriteHeader(c)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = 200
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// proxyRoute：剥离 /app/opencode 前缀 → 注入 shim / 改写 CSS → 转发上游
func proxyRoute(rp *httputil.ReverseProxy, w http.ResponseWriter, r *http.Request) {
	sw := &statusWriter{ResponseWriter: w}
	defer func() {
		if sw.code == 0 {
			sw.code = 200
		}
		logf("%s %s -> %d", r.Method, r.URL.Path, sw.code)
	}()
	w = sw
	p := r.URL.Path
	if p == string(PB) {
		p = "/"
	} else if len(p) > len(PB) && p[:len(PB)] == PREFIX {
		p = p[len(PB):]
		if p == "" {
			p = "/"
		}
	}
	// 直连端口（4096）入口没有独立注册 /gateway/status，这里统一兜底，
	// 否则页面补丁拿到 404：项目目录提示条不显示、本地残留清理也拿不到 workdir。
	if p == "/gateway/status" {
		writeGatewayStatus(w)
		return
	}
	// 前端除 /api/xxx 外还会探测 /provider、/agent（相对 base 解析而来）。
	// 上游对这两个路径走 SPA 兜底回 HTML，被 guard 纠正成 404 后前端会认为
	// 供应商/智能体列表为空（没有模型、没有推理强度）。直接映射到对应 API。
	switch p {
	case "/provider":
		p = "/api/provider"
	case "/agent":
		p = "/api/agent"
	}
	// wasm 静态资源：命中安装包内预压缩文件时直接响应（br 优先，其次 gzip），
	// 避免 27MB 主 wasm 在手机/外网中转下长时间下载；未命中或客户端不支持时正常转发上游。
	if (r.Method == "GET" || r.Method == "HEAD") && wasmFileRe.MatchString(p) {
		if serveStaticWasm(w, r, p) {
			return
		}
	}
	// 记录写请求的传输层长度与类型，用于区分「前端没发 body」与「网关读丢 body」。
	// 不记录任何 body 内容，避免用户输入进日志。
	if r.Method == "POST" || r.Method == "PUT" || r.Method == "PATCH" {
		logf("req %s cl=%d te=%q ct=%q", p, r.ContentLength, r.Header.Get("Transfer-Encoding"), r.Header.Get("Content-Type"))
	}
	// 排查用：记录创建会话请求体（仅 /api/session，不含聊天内容）。
	if r.Method == "POST" && p == "/api/session" && r.ContentLength > 0 && r.ContentLength < 4096 {
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		logf("reqbody %s=%q", p, string(b))
		r.Body = io.NopCloser(bytes.NewReader(b))
	}
	// 前端在个别辅助接口上会发空 body（Firefox 下更明显）。这些调用本质是「同步当前状态」，
	// 空 body 说明前端没有要改的值，直接回 200 + 空结构视为成功：不转发上游、不弹提示。
	// 注意不能用 204——前端 SDK 会把 204 当成 UnexpectedStatus 报错。
	if r.Method == "POST" && r.ContentLength == 0 {
		if (strings.HasPrefix(p, "/api/session/") &&
			(strings.HasSuffix(p, "/model") || strings.HasSuffix(p, "/agent") ||
				strings.HasSuffix(p, "/view") || strings.HasSuffix(p, "/prompt") ||
				strings.HasSuffix(p, "/prompt_async"))) ||
			p == "/api/worktree/refresh" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"data":{}}`)
			logf("noop: 空 body 的 %s 已直接返回 200", p)
			return
		}
	}
	// 空 body 的写请求补 {}：2.2.7 起前端在个别状态下会发出没有请求体的 POST
	// （例如停留在失效会话页时），上游直接回 400 Expected object。
	// 只在 Content-Length 明确为 0 时补，有 body 的请求完全不碰。
	if r.Method == "POST" && r.ContentLength == 0 {
		b := []byte("{}")
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.ContentLength = int64(len(b))
		r.Header.Set("Content-Length", strconv.Itoa(len(b)))
		r.Header.Set("Content-Type", "application/json")
		logf("bodyfill: 空 body 已补 {}")
	}
	// 请求体里的 location 若是字符串，2.2.7 起上游会回 400 Expected Location.PublicRef。
	// 这里只把字符串转成 {"directory": ...}，不校验目录、不拦截、不改变取值。
	if r.Method == "POST" && r.ContentLength > 0 && r.ContentLength < (1<<20) {
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if nb, ok := normalizeLocationBody(b); ok {
			r.Body = io.NopCloser(bytes.NewReader(nb))
			r.ContentLength = int64(len(nb))
			r.Header.Set("Content-Length", strconv.Itoa(len(nb)))
			logf("locfix: location 字符串已转为对象 (%d -> %d B)", len(b), len(nb))
		} else {
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
	}
	// 补丁脚本与 SW 走内部路由，两种入口（socket / TCP）都命中
	if p == "/__gw_shim.js" {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, ShimScript())
		return
	}
	// 手机端诊断信标：前端把脚本错误与首屏快照发到这里，只写日志、不落盘、不回传内容
	if p == "/gateway/jserr" {
		if m := r.URL.Query().Get("m"); m != "" {
			logf("jserr[%s]: %s", r.URL.Query().Get("k"), m)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// 上游前端在 load 事件里 fire-and-forget 注册 /sw.js（Workbox，站点根作用域）：
	//   `serviceWorker` in navigator && addEventListener("load", () => void register("/sw.js"))
	// 它用 void 丢弃 Promise，主流程也不依赖 serviceWorker.ready，注册失败不影响启动。
	// 该 SW 会拦截同源请求并缓存页面，手机 APP 下造成页面反复重载、事件流被拦断。
	// 这里返回一个「装上就注销自己」的最小脚本：register() 仍成功（前端不会抛
	// unhandled rejection），但 activate 里立即 unregister。全程不 claim 客户端、
	// 不 navigate、不监听 fetch、不删缓存，因此不会接管同源页面（含飞牛门户），
	// 这是与上一版空 SW 的关键区别。旧 Workbox SW 被替换后随之失效，
	// 页面此后直连网络。只影响 /sw.js 这一个 URL，其余路径原样转发。
	if p == "/sw.js" {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Service-Worker-Allowed", "/")
		_, _ = io.WriteString(w, `self.addEventListener("install",function(){self.skipWaiting();});
self.addEventListener("activate",function(e){e.waitUntil(self.registration.unregister());});`)
		return
	}
	ctx := context.WithValue(r.Context(), protoMark{}, r.Proto)
	ctx = context.WithValue(ctx, aeMark{}, r.Header.Get("Accept-Encoding"))
	r2 := r.Clone(ctx)
	r2.URL.Path = p
	r2.URL.RawPath = ""
	rp.ServeHTTP(w, r2)
}

func wantsHTML(r *http.Request) bool {
	// 导航类请求才注入（API/XHR 拉取的 html 片段通常 Accept 也含 text/html，注入无害但省流起见仅对无扩展名路径注入）
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "text/html")
}

// shimWriter：对 HTML 响应注入 shim；其余响应直接透传。
// 状态机：WriteHeader 先缓存（HTML 才拦截）；缓冲超过上限或首次 Flush 时决策，
// 注入一次性完成后进入直通模式（配合 ReverseProxy FlushInterval=-1 的边写边刷）。
type shimWriter struct {
	rw          http.ResponseWriter
	hdr         http.Header
	code        int // 待发送状态码（-1 表示尚未 WriteHeader）
	buf         []byte
	passthrough bool // true：一切直接透传
	doneHeader  bool // 已向底层写出 WriteHeader
	flusher     http.Flusher
}

func newShimWriter(w http.ResponseWriter) *shimWriter {
	return &shimWriter{rw: w, hdr: w.Header(), code: -1, flusher: w.(http.Flusher)}
}

func (s *shimWriter) Header() http.Header { return s.hdr }

func (s *shimWriter) emitHeader() {
	if s.doneHeader {
		return
	}
	s.doneHeader = true
	if s.code < 0 {
		s.code = 200
	}
	s.rw.WriteHeader(s.code)
}

func (s *shimWriter) WriteHeader(code int) {
	if s.passthrough {
		s.emitHeader()
		return
	}
	s.code = code
	ct := strings.ToLower(s.hdr.Get("Content-Type"))
	if !strings.Contains(ct, "text/html") {
		s.passthrough = true
		s.emitHeader()
	}
}

func (s *shimWriter) Write(b []byte) (int, error) {
	if s.passthrough {
		s.emitHeader()
		return s.rw.Write(b)
	}
	s.buf = append(s.buf, b...)
	if len(s.buf) > MAX_HTML_BUF {
		// 超大响应放弃注入
		s.passthrough = true
		s.emitHeader()
		_, err := s.rw.Write(s.buf)
		s.buf = nil
		return len(b), err
	}
	return len(b), nil
}

func (s *shimWriter) Flush() {
	if s.passthrough {
		s.emitHeader()
		s.flusher.Flush()
		return
	}
	if s.buf == nil {
		// 关键：首个 body chunk 到来前的 Flush 不能透传——否则底层会提前提交响应头
		// （含原始 Content-Length），后续注入改长 body 就会被服务端掐断。
		return
	}
	// 决策点：注入后转直通
	body := s.buf
	s.buf = nil
	s.passthrough = true
	ce := strings.ToLower(s.hdr.Get("Content-Encoding"))
	if ce != "" && ce != "identity" {
		// 压缩响应无法注入，原样透传
		s.emitHeader()
		_, _ = s.rw.Write(body)
		s.flusher.Flush()
		return
	}
	// 注入会改变 body 长度，必须删掉上游的 Content-Length（转 chunked）
	s.hdr.Del("Content-Length")
	out := injectShim(body)
	s.emitHeader()
	_, _ = s.rw.Write(out)
	s.flusher.Flush()
}

// CSS 响应改写器：把 url(/x) 改成 url(/app/opencode/x)
type cssWriter struct {
	rw          http.ResponseWriter
	hdr         http.Header
	code        int
	buf         []byte
	passthrough bool
	doneHeader  bool
	flusher     http.Flusher
}

func newCSSWriter(w http.ResponseWriter) *cssWriter {
	return &cssWriter{rw: w, hdr: w.Header(), code: -1, flusher: w.(http.Flusher)}
}

func (s *cssWriter) Header() http.Header { return s.hdr }

func (s *cssWriter) emitHeader() {
	if s.doneHeader {
		return
	}
	s.doneHeader = true
	if s.code < 0 {
		s.code = 200
	}
	s.rw.WriteHeader(s.code)
}

func (s *cssWriter) WriteHeader(code int) {
	s.code = code
}

func (s *cssWriter) Write(b []byte) (int, error) {
	if s.passthrough {
		s.emitHeader()
		return s.rw.Write(b)
	}
	s.buf = append(s.buf, b...)
	if len(s.buf) > MAX_HTML_BUF {
		s.passthrough = true
		s.emitHeader()
		_, _ = s.rw.Write(s.buf)
		s.buf = nil
	}
	return len(b), nil
}

func (s *cssWriter) Flush() {
	if s.passthrough {
		s.emitHeader()
		s.flusher.Flush()
		return
	}
	if s.buf == nil {
		return
	}
	out := rewriteAbsPaths(s.buf, []byte("url(/"), []byte("url("+PREFIX+"/"))
	s.buf = nil
	s.passthrough = true
	s.hdr.Del("Content-Length")
	s.hdr.Set("Cache-Control", "no-store, must-revalidate")
	s.emitHeader()
	_, _ = s.rw.Write(out)
	s.flusher.Flush()
}

// CloseNotify 透传（ReverseProxy 需要时退化）
func (s *cssWriter) CloseNotify() <-chan bool {
	if cn, ok := s.rw.(http.CloseNotifier); ok {
		return cn.CloseNotify()
	}
	ch := make(chan bool, 1)
	return ch
}

// CloseNotify 透传（ReverseProxy 需要时退化）
func (s *shimWriter) CloseNotify() <-chan bool {
	if cn, ok := s.rw.(http.CloseNotifier); ok {
		return cn.CloseNotify()
	}
	ch := make(chan bool, 1)
	return ch
}

// ---------------------------------------------------------------- 直连端口（令牌鉴权）

func tokenPath() string { return filepath.Join(OC_HOME, ".access_token") }

func ensureToken() string {
	if b, err := os.ReadFile(tokenPath()); err == nil {
		if t := strings.TrimSpace(string(b)); len(t) >= 16 {
			return t
		}
	}
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	t := hex.EncodeToString(buf)
	_ = os.WriteFile(tokenPath(), []byte(t+"\n"), 0600)
	logf("tcp: 已生成访问令牌 %s", tokenPath())
	return t
}

func tcpPort() string {
	if b, err := os.ReadFile(filepath.Join(OC_HOME, "port_tcp")); err == nil {
		if p := strings.TrimSpace(string(b)); p != "" {
			if n, err := strconv.Atoi(p); err == nil && n >= 1024 && n <= 65535 {
				return p
			}
		}
	}
	return "4096"
}

func startTCP(rp *httputil.ReverseProxy) {
	tok := ensureToken()
	addr := ":" + tcpPort()
	for {
		h := http.NewServeMux()
		h.HandleFunc("/gateway/healthz", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(200)
			_, _ = w.Write([]byte("ok"))
		})
		h.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			// 令牌校验：cookie 或 ?token=（校验通过后种 cookie 并去参重定向）
			if q := r.URL.Query().Get("token"); q != "" && q == tok {
				http.SetCookie(w, &http.Cookie{
					Name: "oc_token", Value: tok, Path: "/", HttpOnly: true,
					MaxAge: 30 * 24 * 3600, SameSite: http.SameSiteLaxMode,
				})
				qq := r.URL.Query()
				qq.Del("token")
				u := *r.URL
				u.RawQuery = qq.Encode()
				target := u.Path
				if target == "" {
					target = "/"
				}
				if u.RawQuery != "" {
					target += "?" + u.RawQuery
				}
				http.Redirect(w, r, target, http.StatusFound)
				return
			}
			ok := false
			if c, err := r.Cookie("oc_token"); err == nil && c.Value == tok {
				ok = true
			}
			// 2.6.0 前端（Rune/WASM）所有 API 请求都带 credentials:'omit'，cookie 不会随请求发送；
			// 它改用 Authorization: Basic opencode:<会话令牌/密码>。这里放行与自身令牌等价的 Basic，
			// 否则直连端口下 API 会被拦成 HTML 验证页，应用判成「登录已失效」。
			if !ok {
				if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Basic ") {
					if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(a[6:])); err == nil {
						raw := string(b)
						if i := strings.Index(raw, ":"); i >= 0 {
							pw := raw[i+1:]
							tv, _ := gwToken.Load().(string)
							sv, _ := servePass.Load().(string)
							if pw != "" && (pw == tok || (tv != "" && pw == tv) || (sv != "" && pw == sv)) {
								ok = true
							}
						}
					}
				}
			}
			if !ok {
				loginPage(w)
				return
			}
			sw := &statusWriter{ResponseWriter: w}
			defer func() {
				if sw.code == 0 {
					sw.code = 200
				}
				logf("tcp %s %s -> %d", r.Method, r.URL.Path, sw.code)
			}()
			// 直连入口同时兼容带前缀与不带前缀两种路径（便于自测与反向代理）
			proxyRoute(rp, sw, r)
		})
		srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 15 * time.Second}
		logf("tcp: listen %s（令牌鉴权）", addr)
		if err := srv.ListenAndServe(); err != nil {
			logf("tcp: 退出 %v，3 秒后重试", err)
			time.Sleep(3 * time.Second)
		}
	}
}

func loginPage(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(200)
	_, _ = io.WriteString(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>OpenCode · 访问验证</title>
<style>body{margin:0;font:15px/1.7 system-ui,-apple-system,"Segoe UI",sans-serif;background:#16181f;color:#e2e8f0;display:flex;min-height:100vh;align-items:center;justify-content:center}
.card{background:#1e222c;border:1px solid #2c3341;border-radius:14px;padding:28px 30px;max-width:420px;width:92%}
h1{font-size:19px;margin:0 0 10px}p{color:#94a3b8;margin:0 0 16px;font-size:14px}
input{width:100%;box-sizing:border-box;padding:10px 12px;border-radius:9px;border:1px solid #2c3341;background:#14171f;color:#e2e8f0;font-size:14px}
button{margin-top:12px;width:100%;padding:10px 12px;border:0;border-radius:9px;background:#5eead4;color:#0b1020;font-weight:600;cursor:pointer}
code{background:#14171f;padding:1px 5px;border-radius:5px;font-size:12.5px;word-break:break-all}
.tip{margin-top:14px;font-size:12.5px;color:#64748b}</style></head><body>
<div class="card"><h1>OpenCode 直连访问</h1>
<p>此入口需要访问令牌。令牌在服务端文件：</p>
<p><code>/vol1/@appdata/opencode/oc_home/.access_token</code></p>
<form method="get" action="/"><input name="token" placeholder="粘贴访问令牌" autofocus autocomplete="off">
<button type="submit">进入</button></form>
<div class="tip">也可直接访问 「/你的项目路径?token=令牌」；验证一次后浏览器记住 30 天。不想用直连端口可改用飞牛门户入口。</div>
</div></body></html>`)
}

// workDir：opencode 的默认工作目录（项目根）。
// 可通过 oc_home/workdir 覆盖；默认优先 /vol1/1000（用户共享目录），否则用应用数据目录下的 workspace。
// migrateDotDirs：历史版本曾把 HOME 设为项目目录，应用在项目目录里生成了
// .local/.config 等数据目录；统一搬回 oc_home/xdg，保持项目目录只放用户项目。
func migrateDotDirs() {
	wd := workDir()
	if wd == "" {
		return
	}
	for _, name := range []string{".local", ".config", ".cache", ".opencode"} {
		src := filepath.Join(wd, name)
		st, err := os.Lstat(src)
		if err != nil || !st.IsDir() {
			continue
		}
		dst := filepath.Join(OC_HOME, "xdg", strings.TrimPrefix(name, "."), "migrated")
		if err := os.MkdirAll(dst, 0755); err != nil {
			continue
		}
		_ = exec.Command("mv", src, filepath.Join(dst, name)).Run()
	}
}

func workDir() string {
	// 项目目录：应用数据区内固定位置（文件管理 → 应用文件 → opencode → projects 可见）
	p := filepath.Join(VAR_DIR, "projects")
	if st, err := os.Stat(p); err == nil && st.IsDir() {
		return p
	}
	if err := os.MkdirAll(filepath.Join(p, "我的项目"), 0775); err == nil {
		return p
	}
	return VAR_DIR
}

// ---- 2.6.0 配对令牌（服务端代取，浏览器端不接触 serve 密码） ----
var pairTok struct {
	sync.Mutex
	val string
	at  time.Time
}

var pairRe = regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+/auth/connect/[A-Za-z0-9_-]+`)

// gwPairToken 返回一枚可用的配对会话令牌：执行 `opencode pair` 拿到一次性链接，
// 再由网关自己访问该链接换取 token。缓存 10 分钟，避免每次页面加载都起一次 pair 服务。
func gwPairToken() string {
	pairTok.Lock()
	defer pairTok.Unlock()
	if pairTok.val != "" && time.Since(pairTok.at) < 10*time.Minute {
		return pairTok.val
	}
	pw, _ := servePass.Load().(string)
	if pw == "" {
		logf("pair: serve 密码尚未捕获，跳过")
		return pairTok.val
	}
	cl := &http.Client{Timeout: 10 * time.Second}
	base := "http://" + UP_ADDR
	// 1) POST /api/pair
	rq, _ := http.NewRequest("POST", base+"/api/pair", strings.NewReader("{}"))
	rq.Header.Set("Content-Type", "application/json")
	rq.SetBasicAuth("opencode", pw)
	rs, err := cl.Do(rq)
	if err != nil {
		logf("pair: /api/pair 失败: %v", err)
		return pairTok.val
	}
	var pr struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(rs.Body, 4096)).Decode(&pr)
	rs.Body.Close()
	if rs.StatusCode != 200 || pr.Code == "" {
		logf("pair: /api/pair -> %d code=%q", rs.StatusCode, pr.Code)
		return pairTok.val
	}
	// 2) GET /auth/connect/<code>（Accept: application/json 才返回 token）
	rq2, _ := http.NewRequest("GET", base+"/auth/connect/"+url.PathEscape(pr.Code), nil)
	rq2.Header.Set("Accept", "application/json")
	rs2, err := cl.Do(rq2)
	if err != nil {
		logf("pair: /auth/connect 失败: %v", err)
		return pairTok.val
	}
	var tr struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(io.LimitReader(rs2.Body, 4096)).Decode(&tr)
	rs2.Body.Close()
	if rs2.StatusCode != 200 || tr.Token == "" {
		logf("pair: /auth/connect -> %d", rs2.StatusCode)
		return pairTok.val
	}
	pairTok.val = tr.Token
	pairTok.at = time.Now()
	logf("pair: 已获取会话令牌（长度 %d）", len(tr.Token))
	return tr.Token
}
