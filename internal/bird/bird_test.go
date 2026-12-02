/*
Copyright (c) 2026 OpenInfra Foundation Europe. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package bird

import (
	"context"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	meridio2v1alpha1 "github.com/nordix/meridio-2/api/v1alpha1"
)

var testConfig = Config{
	SocketPath:     "/var/run/bird/bird.ctl",
	ConfigFile:     "/etc/bird/bird.conf",
	TableID:        4096,
	RulePriority:   100,
	KernelScanTime: 10,
}

var testBGPSpec = meridio2v1alpha1.BgpSpec{
	RemoteASN:  65000,
	LocalASN:   65001,
	HoldTime:   "240s",
	LocalPort:  new(uint16(179)),
	RemotePort: new(uint16(179)),
}

func TestGenerateConfig(t *testing.T) {
	b, err := New(testConfig)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("empty config", testEmptyConfig(b))
	t.Run("with vips", testWithVips(b))
	t.Run("with router", testWithRouter(b))
	t.Run("matches reference config", testMatchesReferenceConfig())
	t.Run("duplicate interface dedup", testDuplicateInterfaceDedup(b))
	t.Run("BGP template selected per family", testBGPTemplateSelectedPerFamily(b))
	t.Run("static router with bfd", testStaticRouterWithBFD(b))
	t.Run("static router bfd params on interface", testStaticRouterBFDParamsOnInterface(b))
	t.Run("static bfd params first alphabetically wins", testStaticBFDParamsFirstAlphabeticallyWins(b))
	t.Run("static router without bfd", testStaticRouterWithoutBFD(b))
	t.Run("static router ipv6 without bfd", testStaticRouterIPv6WithoutBFD(b))
	t.Run("mixed bgp and static routers", testMixedBGPAndStaticRouters(b))
	t.Run("sorted by name with 4 routers", testSortedByName(b))
}

func testEmptyConfig(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		conf, err := b.generateConfig([]string{}, []*meridio2v1alpha1.GatewayRouter{}, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}
		if !strings.Contains(conf, "protocol device") {
			t.Error("missing base config")
		}
	}
}

func testWithVips(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		vips := []string{"20.0.0.1/32", "2001:db8::1/128"}
		conf, err := b.generateConfig(vips, []*meridio2v1alpha1.GatewayRouter{}, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}
		if !strings.Contains(conf, "protocol static VIP4") {
			t.Error("missing VIP4 config")
		}
		if !strings.Contains(conf, "protocol static VIP6") {
			t.Error("missing VIP6 config")
		}
		if !strings.Contains(conf, "20.0.0.1/32") {
			t.Error("missing IPv4 VIP")
		}
		if !strings.Contains(conf, "2001:db8::1/128") {
			t.Error("missing IPv6 VIP")
		}
	}
}

func testWithRouter(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		router := &meridio2v1alpha1.GatewayRouter{
			Name: "test-router",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Address: "192.168.1.1",
				BGP:     &testBGPSpec,
			},
		}
		conf, err := b.generateConfig([]string{}, []*meridio2v1alpha1.GatewayRouter{router}, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}
		if !strings.Contains(conf, "protocol bgp 'NBR-test-router'") {
			t.Error("missing BGP protocol with NBR- prefix")
		}
		if !strings.Contains(conf, "neighbor 192.168.1.1") {
			t.Error("missing neighbor address")
		}
	}
}

func testMatchesReferenceConfig() func(t *testing.T) {
	return func(t *testing.T) {
		logConfig := testConfig
		logConfig.LogParams = BirdLogParams{
			{Type: "stderr", Classes: []string{"info", "warning", "error", "fatal"}},
			{Type: "file", Path: "/var/log/bird.log", Size: 1048576, BackupPath: "/var/log/bird.log.1", Classes: []string{"all"}},
		}
		bWithLogs, err := New(logConfig)
		if err != nil {
			t.Fatal(err)
		}
		router := &meridio2v1alpha1.GatewayRouter{
			Name: "gatewayrouter-sample",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Interface: "vlan-100",
				Address:   "169.254.100.150",
				BGP: &meridio2v1alpha1.BgpSpec{
					RemoteASN:  4200000000,
					LocalASN:   64512,
					LocalPort:  new(uint16(10179)),
					RemotePort: new(uint16(10179)),
					HoldTime:   "3s",
					BFD: &meridio2v1alpha1.BfdSpec{
						MinRx:      "300ms",
						MinTx:      "300ms",
						Multiplier: 3,
					},
				},
			},
		}
		vips := []string{"20.0.0.1/32"}

		got, err := bWithLogs.generateConfig(vips, []*meridio2v1alpha1.GatewayRouter{router}, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}

		want := `
log stderr { info, warning, error, fatal };
log "/var/log/bird.log" 1048576 "/var/log/bird.log.1" all;

# Unix epoch seconds, for machine-readable 'show protocols' timestamps.
timeformat protocol "%s";

protocol device {}

filter gateway_routes {
	if ( net ~ [ 0.0.0.0/0 ] ) then accept;
	if ( net ~ [ 0::/0 ] ) then accept;
	if source = RTS_BGP then accept;
	else reject;
}

filter default_rt {
	if ( net ~ [ 0.0.0.0/0 ] ) then accept;
	if ( net ~ [ 0::/0 ] ) then accept;
	else reject;
}

filter announced_routes {
	if ( net ~ [ 0.0.0.0/0 ] ) then reject;
	if ( net ~ [ 0::/0 ] ) then reject;
	if source = RTS_STATIC && dest != RTD_BLACKHOLE then accept;
	else reject;
}

template bgp BGP_TEMPLATE_V4 {
	debug {events, states, interfaces};
	direct;
	bfd off;
	graceful restart off;
	setkey off;
	ipv4 {
		import none;
		export none;
		next hop self;
	};
}

template bgp BGP_TEMPLATE_V6 {
	debug {events, states, interfaces};
	direct;
	bfd off;
	graceful restart off;
	setkey off;
	ipv6 {
		import none;
		export none;
		next hop self;
	};
}

protocol kernel {
	ipv4 {
		import none;
		export filter gateway_routes;
	};
	scan time 10;
	kernel table 4096;
	merge paths on;
}

protocol kernel {
	ipv6 {
		import none;
		export filter gateway_routes;
	};
	scan time 10;
	kernel table 4096;
	merge paths on;
}

protocol bfd {
	accept direct;
	interface "vlan-100" {};
}

protocol static VIP4 {
	ipv4 { preference 110; };
	route 20.0.0.1/32 via "lo";
}

protocol bgp 'NBR-gatewayrouter-sample' from BGP_TEMPLATE_V4 {
	interface "vlan-100";
	local port 10179 as 64512;
	neighbor 169.254.100.150 port 10179 as 4200000000;
	bfd { min rx interval 300ms; min tx interval 300ms; multiplier 3; };
	hold time 3;
	ipv4 {
		import filter gateway_routes;
		export filter announced_routes;
	};
}`

		if normalizeWhitespace(got) != normalizeWhitespace(want) {
			t.Errorf("config mismatch\nGot:\n%s\n\nWant:\n%s", got, want)
		}
	}
}

func testBGPTemplateSelectedPerFamily(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		routers := []*meridio2v1alpha1.GatewayRouter{
			{
				Name: "gw-v4",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "net1", Address: "192.168.1.1",
					BGP: &testBGPSpec,
				},
			},
			{
				Name: "gw-v6",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "net1", Address: "fd00::1",
					BGP: &testBGPSpec,
				},
			},
		}

		conf, err := b.generateConfig([]string{}, routers, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}

		// Each protocol must select the template matching its own address
		// family, so BIRD only advertises the corresponding AFI/SAFI
		// capability to that peer (see bgpTemplateName in config.go).
		if !strings.Contains(conf, "protocol bgp 'NBR-gw-v4' from BGP_TEMPLATE_V4") {
			t.Errorf("expected IPv4 router to use BGP_TEMPLATE_V4, got:\n%s", conf)
		}
		if !strings.Contains(conf, "protocol bgp 'NBR-gw-v6' from BGP_TEMPLATE_V6") {
			t.Errorf("expected IPv6 router to use BGP_TEMPLATE_V6, got:\n%s", conf)
		}

		// Each template must declare only its own channel, never the other
		// family's — that's the entire point of splitting the template.
		v4Start := strings.Index(conf, "template bgp BGP_TEMPLATE_V4")
		v6Start := strings.Index(conf, "template bgp BGP_TEMPLATE_V6")
		if v4Start == -1 || v6Start == -1 {
			t.Fatalf("expected both BGP_TEMPLATE_V4 and BGP_TEMPLATE_V6 blocks, got:\n%s", conf)
		}
		v4Block := conf[v4Start:v6Start]
		if strings.Contains(v4Block, "ipv6 {") {
			t.Errorf("BGP_TEMPLATE_V4 must not declare an ipv6 channel, got:\n%s", v4Block)
		}
		if !strings.Contains(v4Block, "ipv4 {") {
			t.Errorf("BGP_TEMPLATE_V4 must declare an ipv4 channel, got:\n%s", v4Block)
		}
	}
}

func testDuplicateInterfaceDedup(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		routers := []*meridio2v1alpha1.GatewayRouter{
			{
				Name: "gw-v4",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "net1", Address: "192.168.1.1",
					BGP: &testBGPSpec,
				},
			},
			{
				Name: "gw-v6",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "net1", Address: "fd00::1",
					BGP: &testBGPSpec,
				},
			},
		}

		conf, err := b.generateConfig([]string{}, routers, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}

		count := strings.Count(conf, `interface "net1" {}`)
		if count != 1 {
			t.Errorf("expected 1 BFD interface entry, got %d\n%s", count, conf)
		}
	}
}

func testStaticRouterWithBFD(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		router := &meridio2v1alpha1.GatewayRouter{
			Name: "gw-static",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Interface: "ext-vlan",
				Address:   "169.254.100.254",
				Protocol:  meridio2v1alpha1.RoutingProtocolStatic,
				Static: &meridio2v1alpha1.StaticSpec{
					BFD: &meridio2v1alpha1.BfdSpec{
						MinTx:      "300ms",
						MinRx:      "300ms",
						Multiplier: 3,
					},
				},
			},
		}
		conf, err := b.generateConfig([]string{}, []*meridio2v1alpha1.GatewayRouter{router}, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}
		if !strings.Contains(conf, "protocol static 'NBR-gw-static'") {
			t.Error("missing static protocol")
		}
		if !strings.Contains(conf, "route 0.0.0.0/0 via 169.254.100.254%'ext-vlan' bfd;") {
			t.Errorf("missing static route with bfd, got:\n%s", conf)
		}
	}
}

func testStaticRouterBFDParamsOnInterface(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		router := &meridio2v1alpha1.GatewayRouter{
			Name: "gw-static",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Interface: "ext-vlan",
				Address:   "169.254.100.254",
				Protocol:  meridio2v1alpha1.RoutingProtocolStatic,
				Static: &meridio2v1alpha1.StaticSpec{
					BFD: &meridio2v1alpha1.BfdSpec{
						MinTx:      "300ms",
						MinRx:      "300ms",
						Multiplier: 3,
					},
				},
			},
		}
		conf, err := b.generateConfig([]string{}, []*meridio2v1alpha1.GatewayRouter{router}, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}
		if !strings.Contains(conf, `"ext-vlan" {min rx interval 300ms; min tx interval 300ms; multiplier 3;}`) {
			t.Errorf("missing BFD params on interface block, got:\n%s", conf)
		}
	}
}

func testStaticBFDParamsFirstAlphabeticallyWins(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		routers := []*meridio2v1alpha1.GatewayRouter{
			{
				Name: "m-gateway",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "ext-vlan", Address: "169.254.100.4",
					Protocol: meridio2v1alpha1.RoutingProtocolStatic,
					Static: &meridio2v1alpha1.StaticSpec{
						BFD: &meridio2v1alpha1.BfdSpec{Multiplier: 40},
					},
				},
			},
			{
				Name: "a-gateway",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "ext-vlan", Address: "169.254.100.1",
					Protocol: meridio2v1alpha1.RoutingProtocolStatic,
					Static: &meridio2v1alpha1.StaticSpec{
						BFD: &meridio2v1alpha1.BfdSpec{Multiplier: 10},
					},
				},
			},
			{
				Name: "z-gateway",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "ext-vlan", Address: "169.254.100.5",
					Protocol: meridio2v1alpha1.RoutingProtocolStatic,
					Static: &meridio2v1alpha1.StaticSpec{
						BFD: &meridio2v1alpha1.BfdSpec{Multiplier: 50},
					},
				},
			},
			{
				Name: "c-gateway",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "ext-vlan", Address: "169.254.100.3",
					Protocol: meridio2v1alpha1.RoutingProtocolStatic,
					Static: &meridio2v1alpha1.StaticSpec{
						BFD: &meridio2v1alpha1.BfdSpec{Multiplier: 30},
					},
				},
			},
			{
				Name: "b-gateway",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "ext-vlan", Address: "169.254.100.2",
					Protocol: meridio2v1alpha1.RoutingProtocolStatic,
					Static: &meridio2v1alpha1.StaticSpec{
						BFD: &meridio2v1alpha1.BfdSpec{Multiplier: 20},
					},
				},
			},
		}
		conf, err := b.generateConfig([]string{}, routers, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}
		// "a-gateway" is first alphabetically, so its multiplier (10) wins
		if !strings.Contains(conf, "multiplier 10;") {
			t.Errorf("expected first alphabetical router's BFD params, got:\n%s", conf)
		}
	}
}

func testStaticRouterWithoutBFD(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		router := &meridio2v1alpha1.GatewayRouter{
			Name: "gw-static-no-bfd",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Interface: "ext-vlan",
				Address:   "169.254.100.254",
				Protocol:  meridio2v1alpha1.RoutingProtocolStatic,
				Static:    &meridio2v1alpha1.StaticSpec{},
			},
		}
		conf, err := b.generateConfig([]string{}, []*meridio2v1alpha1.GatewayRouter{router}, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}
		if strings.Contains(conf, "route 0.0.0.0/0 via 169.254.100.254%'ext-vlan' bfd") {
			t.Errorf("bfd should not be on route line when BFD is not configured, got:\n%s", conf)
		}
		if !strings.Contains(conf, "route 0.0.0.0/0 via 169.254.100.254%'ext-vlan';") {
			t.Errorf("missing static route without bfd, got:\n%s", conf)
		}
	}
}

func testStaticRouterIPv6WithoutBFD(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		router := &meridio2v1alpha1.GatewayRouter{
			Name: "gw-static-v6",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Interface: "ext-vlan",
				Address:   "100:100::254",
				Protocol:  meridio2v1alpha1.RoutingProtocolStatic,
				Static:    &meridio2v1alpha1.StaticSpec{},
			},
		}
		conf, err := b.generateConfig([]string{}, []*meridio2v1alpha1.GatewayRouter{router}, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}
		if !strings.Contains(conf, "protocol static 'NBR-gw-static-v6'") {
			t.Error("missing static protocol")
		}
		if !strings.Contains(conf, "route 0::/0 via 100:100::254%'ext-vlan';") {
			t.Errorf("missing static route without bfd, got:\n%s", conf)
		}
	}
}

func testMixedBGPAndStaticRouters(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		routers := []*meridio2v1alpha1.GatewayRouter{
			{
				Name: "bgp-gw",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "net1", Address: "192.168.1.1",
					Protocol: meridio2v1alpha1.RoutingProtocolBGP,
					BGP:      &testBGPSpec,
				},
			},
			{
				Name: "static-gw",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "net1", Address: "192.168.1.2",
					Protocol: meridio2v1alpha1.RoutingProtocolStatic,
					Static: &meridio2v1alpha1.StaticSpec{
						BFD: &meridio2v1alpha1.BfdSpec{},
					},
				},
			},
		}
		conf, err := b.generateConfig([]string{}, routers, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}
		if !strings.Contains(conf, "protocol bgp 'NBR-bgp-gw'") {
			t.Error("missing BGP protocol")
		}
		if !strings.Contains(conf, "protocol static 'NBR-static-gw'") {
			t.Error("missing static protocol")
		}
	}
}

func testSortedByName(b *Bird) func(t *testing.T) {
	return func(t *testing.T) {
		routers := []*meridio2v1alpha1.GatewayRouter{
			{
				Name: "D",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "if_D", Address: "192.168.4.1",
					BGP: &testBGPSpec,
				},
			},
			{
				Name: "B",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "if_B", Address: "192.168.2.1",
					BGP: &testBGPSpec,
				},
			},
			{
				Name: "C",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "if_C", Address: "192.168.3.1",
					BGP: &testBGPSpec,
				},
			},
			{
				Name: "A",
				Spec: meridio2v1alpha1.GatewayRouterSpec{
					Interface: "if_A", Address: "192.168.1.1",
					BGP: &testBGPSpec,
				},
			},
		}

		conf, err := b.generateConfig([]string{}, routers, nil)
		if err != nil {
			t.Fatalf("generateConfig() error = %v", err)
		}

		// Verify BFD interface ordering is sorted alphabetically
		wantIfOrder := []string{`interface "if_A"`, `interface "if_B"`, `interface "if_C"`, `interface "if_D"`}
		prev := 0
		for _, s := range wantIfOrder {
			idx := strings.Index(conf[prev:], s)
			if idx < 0 {
				t.Fatalf("BFD interface %q not found after position %d", s, prev)
			}
			prev += idx + len(s)
		}

		// Verify BGP protocol ordering is sorted by router name
		wantBGPOrder := []string{"NBR-A", "NBR-B", "NBR-C", "NBR-D"}
		prev = 0
		for _, s := range wantBGPOrder {
			idx := strings.Index(conf[prev:], s)
			if idx < 0 {
				t.Fatalf("BGP protocol %q not found after position %d", s, prev)
			}
			prev += idx + len(s)
		}
	}
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestGenerateConfig_Deterministic(t *testing.T) {
	b, err := New(testConfig)
	if err != nil {
		t.Fatal(err)
	}

	routers := []*meridio2v1alpha1.GatewayRouter{
		{
			Name: "router-a",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Interface: "ext1", Address: "169.254.100.1",
				BGP: &testBGPSpec,
			},
		},
		{
			Name: "router-b",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Interface: "ext2", Address: "169.254.100.2",
				BGP: &testBGPSpec,
			},
		},
		{
			Name: "router-c",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Interface: "ext3", Address: "169.254.100.3",
				BGP: &testBGPSpec,
			},
		},
	}

	// Different input orderings must produce identical config output
	vipPermutations := [][]string{
		{"10.0.0.1/32", "10.0.0.2/32", "10.0.0.3/32", "2001:db8::1/128", "2001:db8::2/128", "2001:db8::3/128"},
		{"2001:db8::3/128", "10.0.0.3/32", "2001:db8::1/128", "10.0.0.1/32", "2001:db8::2/128", "10.0.0.2/32"},
		{"10.0.0.3/32", "10.0.0.2/32", "10.0.0.1/32", "2001:db8::3/128", "2001:db8::2/128", "2001:db8::1/128"},
	}

	routerPermutations := [][]*meridio2v1alpha1.GatewayRouter{
		{routers[0], routers[1], routers[2]},
		{routers[2], routers[0], routers[1]},
		{routers[1], routers[2], routers[0]},
	}

	var reference string
	for i, vips := range vipPermutations {
		for j, rts := range routerPermutations {
			conf, err := b.generateConfig(vips, rts, nil)
			if err != nil {
				t.Fatalf("vips[%d] routers[%d]: generateConfig() error = %v", i, j, err)
			}
			if reference == "" {
				reference = conf
			} else if conf != reference {
				t.Fatalf("vips[%d] routers[%d]: config differs from reference (input ordering affected output)", i, j)
			}
		}
	}
}

func TestConfigure_SkipsRewriteWhenUnchanged(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		SocketPath:     dir + "/bird.ctl",
		ConfigFile:     dir + "/bird.conf",
		TableID:        4096,
		RulePriority:   100,
		KernelScanTime: 10,
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b.nl = &netlinkMock{} // avoid real netlink calls
	b.validateConfig = acceptConfig

	vips := []string{"20.0.0.1", "2001:db8::1"}
	routers := []*meridio2v1alpha1.GatewayRouter{
		{
			Name: "router-a",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Interface: "ext1", Address: "169.254.100.1",
				BGP: &testBGPSpec,
			},
		},
	}

	// First Configure writes the config file
	if err := b.Configure(context.Background(), vips, routers, nil); err != nil {
		t.Fatal(err)
	}
	info1, err := os.Stat(cfg.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}

	// Ensure mtime would differ if file is rewritten
	time.Sleep(10 * time.Millisecond)

	// Second Configure with same inputs should skip the write
	if err := b.Configure(context.Background(), vips, routers, nil); err != nil {
		t.Fatal(err)
	}
	info2, err := os.Stat(cfg.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}

	if info2.ModTime() != info1.ModTime() {
		t.Error("config file was rewritten despite no change (skip-if-unchanged guard failed)")
	}
}

func TestTcpAoConfig(t *testing.T) {
	t.Run("nil spec returns empty", func(t *testing.T) {
		if got, err := tcpAoConfig(nil, nil); err != nil || got != "" {
			t.Errorf("expected empty, got %q (err %v)", got, err)
		}
	})

	t.Run("single key", func(t *testing.T) {
		spec := &meridio2v1alpha1.BgpTcpAoSpec{
			Keychain: []meridio2v1alpha1.TcpAoKeyChain{
				{SendId: 1, RecvId: 10, Algorithm: "hmac sha256", SecretName: "s", SecretKey: "k"},
			},
		}
		passwords := map[uint8]string{1: "secret123"}
		got, err := tcpAoConfig(spec, passwords)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(got, "authentication ao;") {
			t.Error("missing 'authentication ao;'")
		}
		if !strings.Contains(got, "send id 1;") {
			t.Error("missing send id")
		}
		if !strings.Contains(got, "recv id 10;") {
			t.Error("missing recv id")
		}
		if !strings.Contains(got, `secret hex:736563726574313233; # "secret123"`) {
			t.Error("missing secret")
		}
		if !strings.Contains(got, "algorithm hmac sha256;") {
			t.Error("missing algorithm")
		}
	})

	t.Run("multiple keys", func(t *testing.T) {
		spec := &meridio2v1alpha1.BgpTcpAoSpec{
			Keychain: []meridio2v1alpha1.TcpAoKeyChain{
				{SendId: 1, RecvId: 11, Algorithm: "hmac sha1", SecretName: "s1", SecretKey: "k1"},
				{SendId: 2, RecvId: 12, Algorithm: "cmac aes128", SecretName: "s2", SecretKey: "k2"},
			},
		}
		passwords := map[uint8]string{1: "pass1", 2: "pass2"}
		got, err := tcpAoConfig(spec, passwords)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if !strings.Contains(got, "send id 1;") || !strings.Contains(got, "send id 2;") {
			t.Error("missing one of the send ids")
		}
		if !strings.Contains(got, "recv id 11;") || !strings.Contains(got, "recv id 12;") {
			t.Error("missing one of the recv ids")
		}
		if !strings.Contains(got, "algorithm hmac sha1;") {
			t.Error("missing hmac sha1 algorithm")
		}
		if !strings.Contains(got, "algorithm cmac aes128;") {
			t.Error("missing cmac aes128 algorithm")
		}
	})

	t.Run("CurrentKeyId selects preferred", func(t *testing.T) {
		currentKey := uint8(2)
		spec := &meridio2v1alpha1.BgpTcpAoSpec{
			CurrentKeyId: &currentKey,
			Keychain: []meridio2v1alpha1.TcpAoKeyChain{
				{SendId: 1, RecvId: 11, Algorithm: "hmac sha1", SecretName: "s1", SecretKey: "k1"},
				{SendId: 2, RecvId: 12, Algorithm: "hmac sha256", SecretName: "s2", SecretKey: "k2"},
			},
		}
		passwords := map[uint8]string{1: "pass1", 2: "pass2"}
		got, err := tcpAoConfig(spec, passwords)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// Key 2 should have preferred, key 1 should not
		parts := strings.Split(got, "key {")
		if len(parts) != 3 {
			t.Fatalf("expected 2 key blocks, got %d", len(parts)-1)
		}
		if strings.Contains(parts[1], "preferred;") {
			t.Error("key 1 should NOT have preferred")
		}
		if !strings.Contains(parts[2], "preferred;") {
			t.Error("key 2 should have preferred")
		}
	})

	t.Run("NextKeyId emits rnext id", func(t *testing.T) {
		nextKey := uint8(3)
		spec := &meridio2v1alpha1.BgpTcpAoSpec{
			NextKeyId: &nextKey,
			Keychain: []meridio2v1alpha1.TcpAoKeyChain{
				{SendId: 1, RecvId: 10, Algorithm: "hmac sha256", SecretName: "s", SecretKey: "k"},
			},
		}
		passwords := map[uint8]string{1: "pass1"}
		got, err := tcpAoConfig(spec, passwords)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if !strings.Contains(got, "rnext id 3;") {
			t.Error("missing rnext id")
		}
	})

	t.Run("no NextKeyId omits rnext id", func(t *testing.T) {
		spec := &meridio2v1alpha1.BgpTcpAoSpec{
			Keychain: []meridio2v1alpha1.TcpAoKeyChain{
				{SendId: 1, RecvId: 10, Algorithm: "hmac sha256", SecretName: "s", SecretKey: "k"},
			},
		}
		passwords := map[uint8]string{1: "pass1"}
		got, err := tcpAoConfig(spec, passwords)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if strings.Contains(got, "rnext id") {
			t.Error("rnext id should not be present when NextKeyId is nil")
		}
	})
}

// TestTcpAoConfigFailsClosed verifies that a TCP-AO spec without usable key
// material is an error rather than a peer rendered without authentication.
func TestTcpAoConfigFailsClosed(t *testing.T) {
	t.Run("empty keychain returns error", func(t *testing.T) {
		spec := &meridio2v1alpha1.BgpTcpAoSpec{Keychain: []meridio2v1alpha1.TcpAoKeyChain{}}
		if got, err := tcpAoConfig(spec, nil); err == nil {
			t.Errorf("expected error, got %q", got)
		}
	})

	t.Run("no resolved keys returns error", func(t *testing.T) {
		spec := &meridio2v1alpha1.BgpTcpAoSpec{
			Keychain: []meridio2v1alpha1.TcpAoKeyChain{
				{SendId: 1, Algorithm: "hmac sha256", SecretName: "s", SecretKey: "k"},
			},
		}
		for name, passwords := range map[string]map[uint8]string{
			"nil map":   nil,
			"empty map": {},
		} {
			if got, err := tcpAoConfig(spec, passwords); err == nil {
				t.Errorf("%s: expected error, got %q", name, got)
			}
		}
	})

	t.Run("partially resolved keychain returns error", func(t *testing.T) {
		spec := &meridio2v1alpha1.BgpTcpAoSpec{
			Keychain: []meridio2v1alpha1.TcpAoKeyChain{
				{SendId: 1, RecvId: 1, Algorithm: "hmac sha256", SecretName: "s", SecretKey: "k1"},
				{SendId: 2, RecvId: 2, Algorithm: "hmac sha256", SecretName: "s", SecretKey: "k2"},
			},
		}
		got, err := tcpAoConfig(spec, map[uint8]string{1: "secret1"})
		if err == nil {
			t.Fatalf("expected error, got %q", got)
		}
		if got != "" {
			t.Errorf("no config must be returned alongside an error, got %q", got)
		}
		if !strings.Contains(err.Error(), "send id 2") {
			t.Errorf("error should name the unresolved key: %v", err)
		}
		if strings.Contains(err.Error(), "secret1") {
			t.Errorf("error must not include key material: %v", err)
		}
	})
}

// TestMd5Config covers the deprecated BGP MD5 (RFC2385) rendering helper.
//
//nolint:staticcheck // SA1019: this test exercises the deprecated MD5 mechanism.
func TestMd5Config(t *testing.T) {
	t.Run("nil spec returns empty", func(t *testing.T) {
		if got, err := md5Config(nil, "pw"); err != nil || got != "" {
			t.Errorf("expected empty, got %q (err %v)", got, err)
		}
	})

	// MD5 requested but no key must never render a peer without
	// authentication: fail closed.
	t.Run("missing password returns error", func(t *testing.T) {
		spec := &meridio2v1alpha1.BgpMd5Spec{SecretName: "s", SecretKey: "k"}
		if got, err := md5Config(spec, ""); err == nil {
			t.Errorf("expected error when password unresolved, got %q", got)
		}
	})

	t.Run("renders quoted password line", func(t *testing.T) {
		// The raw key is emitted verbatim between quotes. No human-readable
		// comment is added: the quoted key is already readable.
		spec := &meridio2v1alpha1.BgpMd5Spec{SecretName: "s", SecretKey: "k"}
		got, err := md5Config(spec, "s3cr3t")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := `password "s3cr3t";`; got != want {
			t.Errorf("unexpected rendering:\n got %q\nwant %q", got, want)
		}
	})

	t.Run("representable special characters are emitted verbatim", func(t *testing.T) {
		// A backslash is representable (BIRD stores it literally, no unescaping)
		// and must be emitted as-is, not doubled.
		spec := &meridio2v1alpha1.BgpMd5Spec{SecretName: "s", SecretKey: "k"}
		got, err := md5Config(spec, `a\b`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := `password "a\b";`; got != want {
			t.Errorf("unexpected rendering:\n got %q\nwant %q", got, want)
		}
		if strings.ContainsAny(got, "\n\r") {
			t.Errorf("rendered line must be single-line: %q", got)
		}
	})

	t.Run("unrepresentable key returns error", func(t *testing.T) {
		// md5Config enforces the gate at the rendering site (defense-in-depth):
		// a key that is not allowed must never be rendered, even if a caller
		// failed to validate it.
		spec := &meridio2v1alpha1.BgpMd5Spec{SecretName: "s", SecretKey: "k"}
		for _, pw := range []string{`has"quote`, "has\nnewline", "has\x00nul", strings.Repeat("a", maxKeyLength+1)} {
			if got, err := md5Config(spec, pw); err == nil {
				t.Errorf("md5Config(%q) = %q, nil; want error", pw, got)
			}
		}
	})
}

// TestBirdBytestring verifies that key material is encoded as a BIRD "hex:"
// bytestring that reproduces the exact input bytes, including bytes that cannot
// appear in a BIRD quoted string.
func TestBirdBytestring(t *testing.T) {
	cases := map[string]string{
		"":             "hex:",
		"abc":          "hex:616263",
		"a\"b\\c\n":    "hex:6122625c630a",
		"\x00\xff\x80": "hex:00ff80", // NUL and non-UTF-8 bytes
	}
	for in, want := range cases {
		if got := birdBytestring(in); got != want {
			t.Errorf("birdBytestring(%q) = %q, want %q", in, got, want)
		}
		// Round-trip: the hex payload must decode back to the original bytes.
		raw, err := hex.DecodeString(strings.TrimPrefix(want, "hex:"))
		if err != nil {
			t.Fatalf("decode %q: %v", want, err)
		}
		if string(raw) != in {
			t.Errorf("round-trip mismatch: decoded %q, want %q", string(raw), in)
		}
	}
}

// TestBirdSecretComment verifies the human-readable comment body is single-line
// (so it cannot terminate a "#" comment early) and readable.
func TestBirdSecretComment(t *testing.T) {
	cases := map[string]string{
		"mypassword": `"mypassword"`,
		"a\"b\\c":    `"a\"b\\c"`,
		"line1\nl2":  `"line1\nl2"`,
	}
	for in, want := range cases {
		got := birdSecretComment(in)
		if got != want {
			t.Errorf("birdSecretComment(%q) = %q, want %q", in, got, want)
		}
		if strings.ContainsAny(got, "\n\r") {
			t.Errorf("comment for %q contains a line break: %q", in, got)
		}
	}
}

// TestValidateMd5Key verifies the MD5 key gate: empty and over-length keys are
// rejected, and so are keys containing bytes that are not allowed (NUL, double
// quote, newline, carriage return). Everything else,
// including a backslash and non-ASCII bytes, is accepted.
func TestValidateMd5Key(t *testing.T) {
	ok := []string{"plainkey", `with\backslash`, "sp ace", "\xc3\xa9", "tab\tok", strings.Repeat("a", maxKeyLength)}
	for _, s := range ok {
		if err := ValidateMd5Key(s); err != nil {
			t.Errorf("ValidateMd5Key(%q) = %v, want nil", s, err)
		}
	}
	bad := []string{"", strings.Repeat("a", maxKeyLength+1), "has\x00nul", `has"quote`, "has\nnewline", "has\rcr"}
	for _, s := range bad {
		if err := ValidateMd5Key(s); err == nil {
			t.Errorf("ValidateMd5Key(%q) = nil, want error", s)
		}
	}
}

// TestValidateTcpAoKey verifies the TCP-AO key gate: only the shared non-empty
// and length checks apply. TCP-AO keys are hex-encoded, so bytes that would be
// rejected for MD5 (NUL, double quote, CR, LF) are accepted here.
func TestValidateTcpAoKey(t *testing.T) {
	ok := []string{"plainkey", "has\x00nul", `has"quote`, "has\nnewline", "has\rcr", strings.Repeat("a", maxKeyLength)}
	for _, s := range ok {
		if err := ValidateTcpAoKey(s); err != nil {
			t.Errorf("ValidateTcpAoKey(%q) = %v, want nil", s, err)
		}
	}
	bad := []string{"", strings.Repeat("a", maxKeyLength+1)}
	for _, s := range bad {
		if err := ValidateTcpAoKey(s); err == nil {
			t.Errorf("ValidateTcpAoKey(%q) = nil, want error", s)
		}
	}
}

// TestTcpAoConfigSpecialBytes verifies a TCP-AO secret with bytes that would
// corrupt a quoted string is rendered as a lossless hex bytestring and the
// secret is never emitted as a quoted string.
func TestTcpAoConfigSpecialBytes(t *testing.T) {
	spec := &meridio2v1alpha1.BgpTcpAoSpec{
		Keychain: []meridio2v1alpha1.TcpAoKeyChain{
			{SendId: 1, RecvId: 2, Algorithm: "hmac sha256", SecretName: "s", SecretKey: "k"},
		},
	}
	got, err := tcpAoConfig(spec, map[uint8]string{1: "a\"b\\c\n"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(got, `secret hex:6122625c630a; # "a\"b\\c\n"`) {
		t.Errorf("missing lossless hex secret with readable comment:\n%s", got)
	}
	// Isolate the secret line and ensure the key material before the comment
	// is a bytestring, not a quoted string.
	for line := range strings.SplitSeq(got, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "secret ") {
			continue
		}
		directive, _, _ := strings.Cut(trimmed, "#")
		if strings.Contains(directive, `"`) {
			t.Errorf("secret must be a hex bytestring, not quoted: %q", directive)
		}
	}
}

func TestGenerateConfigWithTcpAo(t *testing.T) {
	b, err := New(testConfig)
	if err != nil {
		t.Fatal(err)
	}
	router := &meridio2v1alpha1.GatewayRouter{
		Name: "gw-ao",
		Spec: meridio2v1alpha1.GatewayRouterSpec{
			Interface: "eth0",
			Address:   "10.0.0.1",
			BGP: &meridio2v1alpha1.BgpSpec{
				RemoteASN:  65000,
				LocalASN:   65001,
				HoldTime:   "240s",
				LocalPort:  new(uint16(179)),
				RemotePort: new(uint16(179)),
				Authentication: &meridio2v1alpha1.BgpAuthentication{
					Type: meridio2v1alpha1.BgpAuthTypeTcpAo,
					TcpAo: &meridio2v1alpha1.BgpTcpAoSpec{
						Keychain: []meridio2v1alpha1.TcpAoKeyChain{
							{SendId: 5, RecvId: 7, Algorithm: "hmac sha256", SecretName: "bgp-secret", SecretKey: "key"},
						},
					},
				},
			},
		},
	}
	auth := map[string]ResolvedAuth{"gw-ao": {TcpAoPasswords: map[uint8]string{5: "mypassword"}}}

	conf, err := b.generateConfig([]string{}, []*meridio2v1alpha1.GatewayRouter{router}, auth)
	if err != nil {
		t.Fatalf("generateConfig() error = %v", err)
	}

	if !strings.Contains(conf, "authentication ao;") {
		t.Error("missing 'authentication ao;' in generated config")
	}
	if !strings.Contains(conf, `secret hex:6d7970617373776f7264; # "mypassword"`) {
		t.Error("missing secret in generated config")
	}
	if !strings.Contains(conf, "send id 5;") {
		t.Error("missing send id in generated config")
	}
	if !strings.Contains(conf, "recv id 7;") {
		t.Error("missing recv id in generated config")
	}
	if !strings.Contains(conf, "algorithm hmac sha256;") {
		t.Error("missing algorithm in generated config")
	}
}

// TestGenerateConfigWithMd5 covers the deprecated BGP MD5 (RFC2385) rendering
// path end-to-end: a GatewayRouter using MD5 produces a single password line in
// its BGP protocol block, with the resolved key emitted as a quoted string.
//
//nolint:staticcheck // SA1019: this test exercises the deprecated MD5 mechanism.
func TestGenerateConfigWithMd5(t *testing.T) {
	b, err := New(testConfig)
	if err != nil {
		t.Fatal(err)
	}
	router := &meridio2v1alpha1.GatewayRouter{
		Name: "gw-md5",
		Spec: meridio2v1alpha1.GatewayRouterSpec{
			Interface: "eth0",
			Address:   "10.0.0.1",
			BGP: &meridio2v1alpha1.BgpSpec{
				RemoteASN:  65000,
				LocalASN:   65001,
				HoldTime:   "240s",
				LocalPort:  new(uint16(179)),
				RemotePort: new(uint16(179)),
				Authentication: &meridio2v1alpha1.BgpAuthentication{
					Type: meridio2v1alpha1.BgpAuthTypeMd5,
					Md5: &meridio2v1alpha1.BgpMd5Spec{
						SecretName: "bgp-secret",
						SecretKey:  "key",
					},
				},
			},
		},
	}
	auth := map[string]ResolvedAuth{"gw-md5": {Md5Password: "mypassword"}}

	conf, err := b.generateConfig([]string{}, []*meridio2v1alpha1.GatewayRouter{router}, auth)
	if err != nil {
		t.Fatalf("generateConfig() error = %v", err)
	}

	if !strings.Contains(conf, `password "mypassword";`) {
		t.Error("missing MD5 password line in generated config")
	}
	// MD5 and TCP-AO are mutually exclusive; the TCP-AO block must be absent.
	if strings.Contains(conf, "authentication ao;") {
		t.Error("unexpected TCP-AO block in MD5-only config")
	}
}

// TestGenerateConfigFailsClosedOnMissingAuth verifies that a GatewayRouter
// requesting authentication is never rendered without it, even when the caller
// passes no resolved key material for the router.
//
//nolint:staticcheck // SA1019: this test exercises the deprecated MD5 mechanism.
func TestGenerateConfigFailsClosedOnMissingAuth(t *testing.T) {
	newRouter := func(auth *meridio2v1alpha1.BgpAuthentication) *meridio2v1alpha1.GatewayRouter {
		return &meridio2v1alpha1.GatewayRouter{
			Name: "gw-auth",
			Spec: meridio2v1alpha1.GatewayRouterSpec{
				Interface: "eth0",
				Address:   "10.0.0.1",
				BGP: &meridio2v1alpha1.BgpSpec{
					RemoteASN:      65000,
					LocalASN:       65001,
					HoldTime:       "240s",
					LocalPort:      new(uint16(179)),
					RemotePort:     new(uint16(179)),
					Authentication: auth,
				},
			},
		}
	}
	tcpAoAuth := &meridio2v1alpha1.BgpAuthentication{
		Type: meridio2v1alpha1.BgpAuthTypeTcpAo,
		TcpAo: &meridio2v1alpha1.BgpTcpAoSpec{
			Keychain: []meridio2v1alpha1.TcpAoKeyChain{
				{SendId: 1, RecvId: 1, Algorithm: "hmac sha256", SecretName: "s", SecretKey: "k"},
			},
		},
	}
	md5Auth := &meridio2v1alpha1.BgpAuthentication{
		Type: meridio2v1alpha1.BgpAuthTypeMd5,
		Md5:  &meridio2v1alpha1.BgpMd5Spec{SecretName: "s", SecretKey: "k"},
	}

	cases := map[string]struct {
		auth     *meridio2v1alpha1.BgpAuthentication
		resolved map[string]ResolvedAuth
	}{
		"tcp-ao, router absent from resolved auth": {tcpAoAuth, nil},
		"tcp-ao, no keys resolved":                 {tcpAoAuth, map[string]ResolvedAuth{"gw-auth": {}}},
		"md5, router absent from resolved auth":    {md5Auth, nil},
		"md5, empty password":                      {md5Auth, map[string]ResolvedAuth{"gw-auth": {}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b := &Bird{}
			conf, err := b.generateConfig([]string{}, []*meridio2v1alpha1.GatewayRouter{newRouter(tc.auth)}, tc.resolved)
			if err == nil {
				t.Fatalf("expected error, got config:\n%s", conf)
			}
			if !strings.Contains(err.Error(), `router "gw-auth"`) {
				t.Errorf("error should name the router: %v", err)
			}
		})
	}

	t.Run("no authentication requested renders without error", func(t *testing.T) {
		b := &Bird{}
		conf, err := b.generateConfig([]string{}, []*meridio2v1alpha1.GatewayRouter{newRouter(nil)}, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(conf, "authentication ao;") || strings.Contains(conf, "password ") {
			t.Errorf("unexpected authentication in config:\n%s", conf)
		}
	})
}
