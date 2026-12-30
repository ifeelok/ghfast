package main

import (
	"testing"
)

func TestResolveArgs(t *testing.T) {
	got := resolveArgs([]ipScore{
		{IP: "140.82.121.4", Latency: 30},
		{IP: "140.82.121.5", Latency: 60},
	})

	if len(got) != len(githubHosts)*2 {
		t.Fatalf("参数个数 = %d, 期望 %d", len(got), len(githubHosts)*2)
	}
	for i, host := range githubHosts {
		if got[i*2] != "-c" {
			t.Fatalf("第 %d 项应为 -c, 实际 %q", i*2, got[i*2])
		}
		want := "http.curloptResolve=" + host + ":443:140.82.121.4,140.82.121.5"
		if got[i*2+1] != want {
			t.Fatalf("第 %d 项\n得到 %q\n期望 %q", i*2+1, got[i*2+1], want)
		}
	}
}

func TestResolveArgsEmpty(t *testing.T) {
	if got := resolveArgs(nil); got != nil {
		t.Fatalf("无 IP 时应返回 nil, 实际 %v", got)
	}
}

func TestIsIPv4(t *testing.T) {
	cases := map[string]bool{
		"140.82.121.4":   true,
		"1.1.1.1":        true,
		"2404:6800::200e": false,
		"":               false,
		"github.com":     false,
		"999.1.1.1":      false,
	}
	for in, want := range cases {
		if got := isIPv4(in); got != want {
			t.Fatalf("isIPv4(%q) = %v, 期望 %v", in, got, want)
		}
	}
}

// 校验手填 IP 会被过滤非法值、去重，并排在候选最前面。
func TestCandidatesSkipsInvalid(t *testing.T) {
	t.Setenv("GHFAST_IPS", "1.2.3.4, , not-an-ip, 1.2.3.4")
	got := candidates()

	var count int
	for _, ip := range got {
		if !isIPv4(ip) {
			t.Fatalf("候选里混入了非法地址: %q", ip)
		}
		if ip == "1.2.3.4" {
			count++
		}
	}
	if len(got) == 0 || got[0] != "1.2.3.4" {
		t.Fatalf("手填 IP 应排在最前, 实际: %v", got)
	}
	if count != 1 {
		t.Fatalf("手填 IP 去重失败, 出现 %d 次: %v", count, got)
	}
}
