package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func boolPtr(v bool) *bool { return &v }

func TestCrawlerPolicyDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !c.GlobalAllowHTTP() || !c.Crawler.AllowHTTP {
		t.Fatal("allow_http 应默认开启")
	}
	if c.GlobalAllowExpiredCert() || c.Crawler.AllowExpiredCert {
		t.Fatal("allow_expired_cert 应默认关闭")
	}
}

func TestNodeOverrideDoesNotPolluteGlobalCrawlerPolicy(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	raw := `{"allow_http":false,"allow_expired_cert":true}`
	var o NodeOverride
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		t.Fatal(err)
	}
	c.ApplyValues(o)
	if c.Crawler.AllowHTTP {
		t.Fatal("节点独立覆盖应关闭本节点 allow_http")
	}
	if !c.Crawler.AllowExpiredCert {
		t.Fatal("节点独立覆盖应打开本节点 allow_expired_cert")
	}
	if !c.GlobalAllowHTTP() {
		t.Fatal("节点覆盖不应修改全局 allow_http")
	}
	if c.GlobalAllowExpiredCert() {
		t.Fatal("节点覆盖不应修改全局 allow_expired_cert")
	}
	// 心跳下发与聚合配置都必须带全局值而不是被覆盖后的值
	if got := c.RuntimeJSON(); !strings.Contains(got, `"allow_http":true`) || !strings.Contains(got, `"allow_expired_cert":false`) {
		t.Fatalf("RuntimeJSON 误把节点覆盖写入全局: %s", got)
	}
	if sc := c.SelfConfig(); sc["allow_http"] != false || sc["allow_expired_cert"] != true {
		t.Fatalf("SelfConfig 应反映本节点生效值: %#v", sc)
	}
}

func TestRuntimeJSONToggleUpdatesGlobalBase(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ApplyRuntimeJSON(`{"allow_http":false,"allow_expired_cert":true}`); err != nil {
		t.Fatal(err)
	}
	if c.GlobalAllowHTTP() || c.Crawler.AllowHTTP {
		t.Fatal("运行时保存应关闭全局 allow_http")
	}
	if !c.GlobalAllowExpiredCert() || !c.Crawler.AllowExpiredCert {
		t.Fatal("运行时保存应开启全局 allow_expired_cert")
	}
	if got := c.RuntimeJSON(); !strings.Contains(got, `"allow_http":false`) || !strings.Contains(got, `"allow_expired_cert":true`) {
		t.Fatalf("RuntimeJSON 未包含新值: %s", got)
	}
}
