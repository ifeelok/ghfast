// ghfast 让 git 访问 GitHub 时连接测速后的最优 IP。
//
// 只影响被它启动的那一次 git 进程：不改 hosts、不改系统代理、不装根证书、不留常驻进程。
// 原理是 git 的 http.curloptResolve：保持 SNI 仍为 github.com，因此证书校验照常通过。
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	cacheTTL      = 6 * time.Hour // 缓存有效期
	dialTimeout   = 2 * time.Second
	maxIPs        = 2 // 每个域名钉几个 IP（按延迟排序）
	maxCandidates = 24
)

// githubHosts 是需要钉 IP 的域名，git 走 HTTPS 时只会访问这几个。
var githubHosts = []string{
	"github.com",
	"api.github.com",
	"codeload.github.com",
	"gist.github.com",
	"raw.githubusercontent.com",
	"objects.githubusercontent.com",
}

type ipScore struct {
	IP      string `json:"ip"`
	Latency int64  `json:"latency_ms"`
}

type cacheFile struct {
	Updated time.Time `json:"updated"`
	Entries []ipScore `json:"entries"`
}

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		usage()
		return
	}

	switch args[0] {
	case "-h", "--help", "help":
		usage()
	case "env":
		printEnv(resolve(false))
	case "status":
		status()
	case "refresh":
		scores := resolve(true)
		if len(scores) == 0 {
			os.Exit(1)
		}
		for _, s := range scores {
			fmt.Printf("%-16s %d ms\n", s.IP, s.Latency)
		}
	case "git":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "用法: ghfast git <git 子命令...>")
			os.Exit(2)
		}
		os.Exit(runGit(args[1:], resolve(false)))
	default:
		// 也允许直接透传：ghfast clone <repo>
		os.Exit(runGit(args, resolve(false)))
	}
}

func usage() {
	fmt.Print(`ghfast - 让 git 访问 GitHub 走测速后的最优 IP

用法:
  ghfast git <git 子命令...>   把这一次 git 调用加速（推荐）
  ghfast <git 子命令...>       同上，省略 git 关键字
  eval "$(ghfast env)"         让当前 shell 里所有 git 调用都加速（不改任何文件）
  ghfast status                查看当前使用的 IP 和延迟
  ghfast refresh               强制重新测速并刷新缓存

环境变量:
  GHFAST_IPS=ip1,ip2           手动指定候选 IP，跳过 DoH 解析

缓存:
  `+cachePath()+`（有效期 6 小时）
`)
}

// ---------- IP 解析与测速 ----------

func resolve(force bool) []ipScore {
	if !force {
		if c, err := loadCache(); err == nil && time.Since(c.Updated) < cacheTTL && len(c.Entries) > 0 {
			return c.Entries
		}
	}

	cands := candidates()
	if len(cands) == 0 {
		warn("没有拿到任何候选 IP，将按系统默认方式访问 GitHub")
		return nil
	}

	scores := selectIPs(cands)
	if len(scores) == 0 {
		warn("候选 IP 全部连接失败（443 不通），将按系统默认方式访问；若需要请先确认网络或 VPN")
		return nil
	}

	saveCache(cacheFile{Updated: time.Now(), Entries: scores})
	return scores
}

// candidates 汇总候选 IP：GHFAST_IPS 手填 > DoH 解析 > 系统 DNS。
func candidates() []string {
	seen := map[string]bool{}
	var out []string
	add := func(ip string) {
		ip = strings.TrimSpace(ip)
		if ip == "" || seen[ip] || !isIPv4(ip) {
			return
		}
		seen[ip] = true
		out = append(out, ip)
	}

	for _, raw := range strings.Split(os.Getenv("GHFAST_IPS"), ",") {
		add(raw)
	}
	for _, host := range []string{"github.com", "api.github.com", "codeload.github.com"} {
		for _, ip := range dohLookup(host) {
			add(ip)
		}
	}
	for _, host := range []string{"github.com", "api.github.com"} {
		if addrs, err := net.LookupHost(host); err == nil {
			for _, a := range addrs {
				add(a)
			}
		}
	}

	if len(out) > maxCandidates {
		out = out[:maxCandidates]
	}
	return out
}

// dohLookup 用阿里 DoH 做不受污染解析，返回 A 记录。
func dohLookup(host string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	url := "https://dns.alidns.com/resolve?name=" + host + "&type=A"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil
	}
	var payload struct {
		Answer []struct {
			Data string `json:"data"`
		} `json:"Answer"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return nil
	}

	out := make([]string, 0, len(payload.Answer))
	for _, a := range payload.Answer {
		out = append(out, a.Data)
	}
	return out
}

// probe 连一次 443 并完成 TLS 握手（SNI=github.com），既测速度也验证证书。
func probe(ip string) (time.Duration, bool) {
	dialer := &net.Dialer{Timeout: dialTimeout}
	start := time.Now()
	conn, err := tls.DialWithDialer(dialer, "tcp", net.JoinHostPort(ip, "443"), &tls.Config{
		ServerName: "github.com",
	})
	if err != nil {
		return 0, false
	}
	conn.Close()
	return time.Since(start), true
}

func selectIPs(list []string) []ipScore {
	type result struct {
		ip string
		d  time.Duration
		ok bool
	}

	sem := make(chan struct{}, 8)
	ch := make(chan result, len(list))
	var wg sync.WaitGroup

	for _, ip := range list {
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			d, ok := probe(ip)
			ch <- result{ip: ip, d: d, ok: ok}
		}(ip)
	}

	wg.Wait()
	close(ch)

	scores := make([]ipScore, 0, len(list))
	for r := range ch {
		if r.ok {
			scores = append(scores, ipScore{IP: r.ip, Latency: r.d.Milliseconds()})
		}
	}
	sort.Slice(scores, func(i, j int) bool { return scores[i].Latency < scores[j].Latency })
	if len(scores) > maxIPs {
		scores = scores[:maxIPs]
	}
	return scores
}

// ---------- 执行 git ----------

// resolveArgs 生成 git 的 -c 参数，把每个 GitHub 域名钉到测速 IP 上。
func resolveArgs(scores []ipScore) []string {
	if len(scores) == 0 {
		return nil
	}
	ips := make([]string, 0, len(scores))
	for _, s := range scores {
		ips = append(ips, s.IP)
	}
	addrs := strings.Join(ips, ",")

	args := make([]string, 0, len(githubHosts)*2)
	for _, host := range githubHosts {
		args = append(args, "-c", "http.curloptResolve="+host+":443:"+addrs)
	}
	return args
}

func runGit(args []string, scores []ipScore) int {
	full := append(resolveArgs(scores), args...)

	cmd := exec.Command("git", full...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "ghfast: 启动 git 失败: %v\n", err)
		return 1
	}
	return 0
}

// printEnv 输出 export 语句，供 eval "$(ghfast env)" 在当前 shell 生效。
func printEnv(scores []ipScore) {
	if len(scores) == 0 {
		return
	}
	ips := make([]string, 0, len(scores))
	for _, s := range scores {
		ips = append(ips, s.IP)
	}
	addrs := strings.Join(ips, ",")

	fmt.Printf("export GIT_CONFIG_COUNT=%d\n", len(githubHosts))
	for i, host := range githubHosts {
		fmt.Printf("export GIT_CONFIG_KEY_%d=http.curloptResolve\n", i)
		fmt.Printf("export GIT_CONFIG_VALUE_%d=%s:443:%s\n", i, host, addrs)
	}
}

// ---------- 状态与缓存 ----------

func status() {
	path := cachePath()
	c, err := loadCache()
	if err != nil || len(c.Entries) == 0 {
		fmt.Println("还没有缓存，下次运行时自动测速。")
		fmt.Println("缓存文件:", path)
		return
	}

	age := time.Since(c.Updated).Round(time.Second)
	fresh := "有效"
	if age > cacheTTL {
		fresh = "已过期，下次使用会重新测速"
	}
	fmt.Printf("缓存文件: %s\n", path)
	fmt.Printf("更新时间: %s（%s 前，%s）\n", c.Updated.Format("2006-01-02 15:04:05"), age, fresh)
	fmt.Println("当前 IP:")
	for _, e := range c.Entries {
		fmt.Printf("  %-16s %d ms\n", e.IP, e.Latency)
	}
}

func cachePath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "ghfast", "ips.json")
}

func loadCache() (cacheFile, error) {
	var c cacheFile
	data, err := os.ReadFile(cachePath())
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(data, &c)
	return c, err
}

func saveCache(c cacheFile) {
	path := cachePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	if data, err := json.MarshalIndent(c, "", "  "); err == nil {
		_ = os.WriteFile(path, data, 0o644)
	}
}

func isIPv4(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && ip.To4() != nil
}

func warn(msg string) {
	fmt.Fprintln(os.Stderr, "ghfast: "+msg)
}
