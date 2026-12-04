/*
Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or impliem.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/klog/v2"
	utiliptables "k8s.io/kubernetes/pkg/util/iptables"
	iptest "k8s.io/kubernetes/pkg/util/iptables/testing"

	"github.com/Azure/ip-masq-agent-v2/cmd/ip-masq-agent-v2/testing/fakefs"
)

// turn off glog logging during tests to avoid clutter in output
func TestMain(m *testing.M) {
	_ = flag.Set("logtostderr", "false")
	_ = flag.Set("masq-chain", "IP-MASQ-AGENT")
	ec := m.Run()
	os.Exit(ec)
}

// returns a MasqDaemon with empty config values and a fake iptables interface
func NewFakeMasqDaemon() *MasqDaemon {
	// masqChain is a package-global set from flags in main(); set it here so
	// individual tests do not depend on execution order to populate it.
	masqChain = utiliptables.Chain("IP-MASQ-AGENT")
	iptables := iptest.NewFake()
	iptables.Dump = &iptest.IPTablesDump{
		Tables: []iptest.Table{
			{
				Name: utiliptables.TableNAT,
				Chains: []iptest.Chain{
					{Name: utiliptables.ChainPostrouting},
				},
			},
		},
	}
	ip6tables := iptest.NewIPv6Fake()
	ip6tables.Dump = &iptest.IPTablesDump{
		Tables: []iptest.Table{
			{
				Name: utiliptables.TableNAT,
				Chains: []iptest.Chain{
					{Name: utiliptables.ChainPostrouting},
				},
			},
		},
	}
	return &MasqDaemon{
		config:    &MasqConfig{},
		iptables:  iptables,
		ip6tables: ip6tables,
		fs:        fakefs.NotExistFS{},
	}
}

// Returns a MasqConfig with config values that are the same as the default values when the
// noMasqueradeAllReservedRangesFlag is false.
func NewMasqConfigNoReservedRanges() *MasqConfig {
	return &MasqConfig{
		NonMasqueradeCIDRs: []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"},
		MasqLinkLocal:      false,
	}
}

// Returns a MasqConfig with config values that are the same as the default values when the
// noMasqueradeAllReservedRangesFlag is true.
func NewMasqConfigWithReservedRanges() *MasqConfig {
	return &MasqConfig{
		NonMasqueradeCIDRs: []string{
			"10.0.0.0/8",
			"172.16.0.0/12",
			"192.168.0.0/16",
			"100.64.0.0/10",
			"192.0.0.0/24",
			"192.0.2.0/24",
			"192.88.99.0/24",
			"198.18.0.0/15",
			"198.51.100.0/24",
			"203.0.113.0/24",
			"240.0.0.0/4"},
		MasqLinkLocal: false,
	}
}

// captureLogs redirects klog output to a buffer for the duration of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	// Tests run with logtostderr on by default, which bypasses any output
	// writer; switch it off so SetOutput is actually honored.
	klog.LogToStderr(false)
	klog.SetOutput(&buf)
	t.Cleanup(func() {
		klog.Flush()
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	})
	return &buf
}

// natSaver is the subset of the iptables interface used to dump the nat table.
type natSaver interface {
	SaveInto(table utiliptables.Table, buffer *bytes.Buffer) error
}

// specs for testing config validation
var validateConfigTests = []struct {
	cfg *MasqConfig
	err error
}{
	// Empty CIDR List
	{&MasqConfig{}, nil},
	// Default Config
	{NewMasqConfigNoReservedRanges(), nil},
	// CIDR that doesn't match regex
	{&MasqConfig{NonMasqueradeCIDRs: []string{"abcdefg"}}, fmt.Errorf(cidrParseErrFmt, "abcdefg", fmt.Errorf("invalid CIDR address: %s", "abcdefg"))},
	// Multiple CIDRs, one doesn't match regex
	{&MasqConfig{NonMasqueradeCIDRs: []string{"10.0.0.0/8", "abcdefg"}}, fmt.Errorf(cidrParseErrFmt, "abcdefg", fmt.Errorf("invalid CIDR address: %s", "abcdefg"))},
	// CIDR that matches regex but can't be parsed
	{&MasqConfig{NonMasqueradeCIDRs: []string{"10.256.0.0/16"}}, fmt.Errorf(cidrParseErrFmt, "10.256.0.0/16", fmt.Errorf("invalid CIDR address: %s", "10.256.0.0/16"))},
	// Misaligned CIDR
	{&MasqConfig{NonMasqueradeCIDRs: []string{"10.0.0.1/8"}}, fmt.Errorf(cidrAlignErrFmt, "10.0.0.1/8", "10.0.0.1", "10.0.0.0/8")},
}

// tests the MasqConfig.validate method
func TestConfigValidate(t *testing.T) {
	for _, tt := range validateConfigTests {
		err := tt.cfg.validate()
		if errorToString(err) != errorToString(tt.err) {
			t.Errorf("%+v.validate() => %s, want %s", tt.cfg, errorToString(err), errorToString(tt.err))
		}
	}
}

// specs for testing loading config from fs
var syncConfigTests = []struct {
	desc string            // human readable description of the fs used for the test e.g. "no config file"
	fs   fakefs.FileSystem // filesystem interface
	err  error             // expected error from MasqDaemon.syncConfig(fs)
	cfg  *MasqConfig       // expected values of the configuration after loading from fs
}{
	// happy paths

	{"single valid yaml file, full keys",
		fakefs.StringFS{Files: []fakefs.File{{
			Name: configFilePrefix + "-config-0",
			Path: configPath,
			Content: `
nonMasqueradeCIDRs:
  - 172.16.0.0/12
  - 10.0.0.0/8
masqLinkLocal: true
masqLinkLocalIPv6: true
`}}}, nil, &MasqConfig{
			NonMasqueradeCIDRs: []string{"172.16.0.0/12", "10.0.0.0/8"},
			MasqLinkLocal:      true,
			MasqLinkLocalIPv6:  true}},

	{"single valid yaml file, just nonMasqueradeCIDRs", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: configPath,
		Content: `
nonMasqueradeCIDRs:
  - 192.168.0.0/16
`}}}, nil, &MasqConfig{
		NonMasqueradeCIDRs: []string{"192.168.0.0/16"},
		MasqLinkLocal:      NewMasqConfigNoReservedRanges().MasqLinkLocal}},

	{"single valid yaml file, just masqLinkLocal", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: configPath,
		Content: `
masqLinkLocal: true
`}}}, nil, &MasqConfig{
		NonMasqueradeCIDRs: []string{},
		MasqLinkLocal:      true}},

	{"single valid json file, partial keys", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: configPath,
		Content: `
		{
		  "nonMasqueradeCIDRs": ["172.16.0.0/12", "10.0.0.0/8"],
		  "masqLinkLocal": true
		}
`}}}, nil, &MasqConfig{
		NonMasqueradeCIDRs: []string{"172.16.0.0/12", "10.0.0.0/8"},
		MasqLinkLocal:      true}},

	{"single valid json file, just nonMasqueradeCIDRs", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: configPath,
		Content: `
		{
			"nonMasqueradeCIDRs": ["192.168.0.0/16"]
		}
`}}}, nil, &MasqConfig{
		NonMasqueradeCIDRs: []string{"192.168.0.0/16"},
		MasqLinkLocal:      NewMasqConfigNoReservedRanges().MasqLinkLocal}},

	{"single valid json file, just masqLinkLocal", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: configPath,
		Content: `
		{
			"masqLinkLocal": true
		}
`}}}, nil, &MasqConfig{
		NonMasqueradeCIDRs: []string{},
		MasqLinkLocal:      true}},

	{"single valid json file, all keys with ipv6 cidr", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: configPath,
		Content: `
		{
		  "nonMasqueradeCIDRs": ["172.16.0.0/12", "10.0.0.0/8", "fc00::/7"],
		  "masqLinkLocal": true,
          "masqLinkLocalIPv6": true
		}
		`}}}, nil, &MasqConfig{
		NonMasqueradeCIDRs: []string{"172.16.0.0/12", "10.0.0.0/8", "fc00::/7"},
		MasqLinkLocal:      true,
		MasqLinkLocalIPv6:  true}},

	{"multiple valid json files, full keys, ipv6 cidr", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: configPath,
		Content: `
		{
		  "nonMasqueradeCIDRs": ["172.16.0.0/12", "10.0.0.0/8", "fc00::/7"],
		  "masqLinkLocal": false,
		  "masqLinkLocalIPv6": false
		}
		`}, {
		Name: configFilePrefix + "config-1",
		Path: configPath,
		Content: `
		{
		  "nonMasqueradeCIDRs": ["1.0.0.0/8", "2.2.0.0/16"],
		  "masqLinkLocal": true,
		  "masqLinkLocalIPv6": false
		}
		`},
	}}, nil, &MasqConfig{
		NonMasqueradeCIDRs: []string{"172.16.0.0/12", "10.0.0.0/8", "fc00::/7", "1.0.0.0/8", "2.2.0.0/16"},
		MasqLinkLocal:      true,
		MasqLinkLocalIPv6:  false}},

	{"multiple valid json files, but one not correctly prefixed", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: configPath,
		Content: `
		{
		  "nonMasqueradeCIDRs": ["111.254.0.0/15", "8.0.0.0/8"],
		  "masqLinkLocal": false,
		  "masqLinkLocalIPv6": false
		}
		`}, {
		Name: "bad-prefix-config-1",
		Path: configPath,
		Content: `
		{
		  "nonMasqueradeCIDRs": ["4.4.0.0/8", "6.7.0.0/16"],
		  "masqLinkLocal": true,
		  "masqLinkLocalIPv6": true
		}
		`},
	}}, nil, &MasqConfig{
		NonMasqueradeCIDRs: []string{"111.254.0.0/15", "8.0.0.0/8"},
		MasqLinkLocal:      false,
		MasqLinkLocalIPv6:  false}},

	{"multiple valid yaml files, partial keys, duplicate cidr", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: configPath,
		Content: `
nonMasqueradeCIDRs:
  - 155.128.0.0/9
  - 10.0.0.0/8
masqLinkLocal: false
`}, {
		Name: configFilePrefix + "config-1",
		Path: configPath,
		Content: `
masqLinkLocalIPv6: true
`}, {
		Name: configFilePrefix + "config-2",
		Path: configPath,
		Content: `
nonMasqueradeCIDRs:
  - 10.240.0.0/16
  - 10.0.0.0/8
  - 180.132.128.0/18
`},
	}}, nil, &MasqConfig{
		NonMasqueradeCIDRs: []string{"155.128.0.0/9", "10.0.0.0/8", "10.240.0.0/16", "180.132.128.0/18"},
		MasqLinkLocal:      false,
		MasqLinkLocalIPv6:  true}},

	// sad paths

	{"no config file", fakefs.NotExistFS{}, fmt.Errorf("failed to read config directory, error: open /etc/config/: errno 2"), NewMasqConfigNoReservedRanges()}, // If the file does not exist, defaults should be used

	{"invalid json file", fakefs.StringFS{Files: []fakefs.File{{
		Name:    configFilePrefix + "-config-0",
		Path:    configPath,
		Content: `{*`}}}, fmt.Errorf("failed to unmarshal config file \"ip-masq-config-0\", error: invalid character '*' looking for beginning of object key string"), NewMasqConfigNoReservedRanges()},

	{"invalid yaml file", fakefs.StringFS{Files: []fakefs.File{{
		Name:    configFilePrefix + "-config-0",
		Path:    configPath,
		Content: `*`}}}, fmt.Errorf("failed to convert config file \"ip-masq-config-0\" to JSON, error: yaml: did not find expected alphabetic or numeric character"), NewMasqConfigNoReservedRanges()},

	{"no correctly prefixed file", fakefs.StringFS{Files: []fakefs.File{{
		Name: "bad-prefix-config-0",
		Path: configPath,
		Content: `
		{
		  "nonMasqueradeCIDRs": ["225.255.240.0/20"],
		  "masqLinkLocal": false,
		  "masqLinkLocalIPv6": false
		}
		`},
	}}, nil, NewMasqConfigNoReservedRanges()},

	{"no file in correct directory", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: "",
		Content: `
		{
		  "nonMasqueradeCIDRs": ["225.128.0.0/9"],
		  "masqLinkLocal": false,
		  "masqLinkLocalIPv6": false
		}
		`},
	}}, errors.New("failed to read config file \"ip-masq-config-0\", error: open " + filepath.Join(configPath, configFilePrefix+"-config-0") + ": errno 2"), NewMasqConfigNoReservedRanges()},

	{"single invalid yaml file, empty entry",
		fakefs.StringFS{Files: []fakefs.File{{
			Name: configFilePrefix + "-config-0",
			Path: configPath,
			Content: `
nonMasqueradeCIDRs:
  -
`}}}, fmt.Errorf("config file \"ip-masq-config-0\" is invalid: CIDR \"\" could not be parsed, invalid CIDR address: "), NewMasqConfigNoReservedRanges()},

	{"single invalid yaml file, mix valid and empty values",
		fakefs.StringFS{Files: []fakefs.File{{
			Name: configFilePrefix + "-config-0",
			Path: configPath,
			Content: `
nonMasqueradeCIDRs:
  - 192.168.0.0/24
  -
  - fd88:1234::/80
masqLinkLocal: true
masqLinkLocalIPv6: true
`}}}, fmt.Errorf("config file \"ip-masq-config-0\" is invalid: CIDR \"\" could not be parsed, invalid CIDR address: "), NewMasqConfigNoReservedRanges()},

	{"single invalid yaml file, whitespace",
		fakefs.StringFS{Files: []fakefs.File{{
			Name: configFilePrefix + "-config-0",
			Path: configPath,
			Content: `
nonMasqueradeCIDRs:
  - ""
`}}}, fmt.Errorf("config file \"ip-masq-config-0\" is invalid: CIDR \"\" could not be parsed, invalid CIDR address: "), NewMasqConfigNoReservedRanges()},

	{"multiple yaml configs, one bad config - empty CIDR value",
		fakefs.StringFS{Files: []fakefs.File{{
			Name: configFilePrefix + "-config-0",
			Path: configPath,
			Content: `
nonMasqueradeCIDRs:
  -
`},
			{
				Name: configFilePrefix + "-config-1",
				Path: configPath,
				Content: `
nonMasqueradeCIDRs:
  - 192.168.0.0/24
masqLinkLocal: true
masqLinkLocalIPv6: true
`}}}, fmt.Errorf("config file \"ip-masq-config-0\" is invalid: CIDR \"\" could not be parsed, invalid CIDR address: "), NewMasqConfigNoReservedRanges()},

	{"multiple json files, but one has empty CIDR", fakefs.StringFS{Files: []fakefs.File{{
		Name: configFilePrefix + "-config-0",
		Path: configPath,
		Content: `
	{
	  "nonMasqueradeCIDRs": ["111.254.0.0/15", "8.0.0.0/8"],
	  "masqLinkLocal": false,
	  "masqLinkLocalIPv6": false
	}
	`}, {
		Name: configFilePrefix + "-config-1",
		Path: configPath,
		Content: `
	{
	  "nonMasqueradeCIDRs": [null, "172.168.0.0/16"],
	  "masqLinkLocal": true,
	  "masqLinkLocalIPv6": true
	}
	`},
	}}, fmt.Errorf("config file \"ip-masq-config-1\" is invalid: CIDR \"\" could not be parsed, invalid CIDR address: "), NewMasqConfigNoReservedRanges()},
}

// tests MasqDaemon.syncConfig. On success the daemon must switch to the parsed
// configuration; on failure its active configuration must stay untouched so the
// refresh loop can keep serving the previously applied one.
func TestSyncConfig(t *testing.T) {
	for _, tt := range syncConfigTests {
		_ = flag.Set("enable-ipv6", "true")
		t.Run(tt.desc, func(t *testing.T) {
			m := NewFakeMasqDaemon()
			previous := NewMasqConfigNoReservedRanges()
			m.config = previous
			got, err := m.syncConfig(tt.fs)
			if errorToString(err) != errorToString(tt.err) {
				t.Fatalf("MasqDaemon.syncConfig(fs: %s) => %s, want %s", tt.desc, errorToString(err), errorToString(tt.err))
			}
			if err != nil {
				// Failure path: active configuration must be unchanged.
				if !m.config.equals(previous) {
					t.Errorf("MasqDaemon.syncConfig(fs: %s) changed the active config on error: got %+v, want unchanged %+v", tt.desc, m.config, previous)
				}
				if got != nil {
					t.Errorf("MasqDaemon.syncConfig(fs: %s) returned a config alongside an error", tt.desc)
				}
				return
			}
			if !got.equals(tt.cfg) {
				t.Errorf("MasqDaemon.syncConfig(fs: %s) loaded %+v, want %+v", tt.desc, got, tt.cfg)
			}
			// syncConfig is a pure loader: it must never touch the active
			// configuration; the atomic swap happens in refreshOnce.
			if !m.config.equals(previous) {
				t.Errorf("MasqDaemon.syncConfig(fs: %s) mutated the active config instead of only returning the snapshot", tt.desc)
			}
		})
	}
}

// tests MasqDaemon.syncMasqRules
func TestSyncMasqRules(t *testing.T) {
	masqChain = utiliptables.Chain("IP-MASQ-AGENT")
	var syncMasqRulesTests = []struct {
		desc string      // human readable description of the test
		cfg  *MasqConfig // Masq configuration to use
		err  error       // expected error, if any. If nil, no error expected
		want string      // String expected to be sent to iptables-restore
	}{
		{
			desc: "empty config",
			cfg:  &MasqConfig{},
			want: `*nat
:` + string(utiliptables.ChainPostrouting) + ` - [0:0]
:` + string(masqChain) + ` - [0:0]
-A ` + string(utiliptables.ChainPostrouting) + ` -m comment --comment ` +
				fmt.Sprintf(postRoutingMasqChainCommentFormat, masqChain) + ` -m addrtype ! --dst-type LOCAL -j ` + string(masqChain) + `
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 169.254.0.0/16 -j RETURN
-A ` + string(masqChain) + ` ` + masqRuleComment + ` -j MASQUERADE
COMMIT
`,
		},
		{
			desc: "default config masquerading reserved ranges",
			cfg:  NewMasqConfigNoReservedRanges(),
			want: `*nat
:` + string(utiliptables.ChainPostrouting) + ` - [0:0]
:` + string(masqChain) + ` - [0:0]
-A ` + string(utiliptables.ChainPostrouting) + ` -m comment --comment ` +
				fmt.Sprintf(postRoutingMasqChainCommentFormat, masqChain) + ` -m addrtype ! --dst-type LOCAL -j ` + string(masqChain) + `
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 169.254.0.0/16 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 10.0.0.0/8 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 172.16.0.0/12 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 192.168.0.0/16 -j RETURN
-A ` + string(masqChain) + ` ` + masqRuleComment + ` -j MASQUERADE
COMMIT
`,
		},
		{
			desc: "default config not masquerading reserved ranges",
			cfg:  NewMasqConfigWithReservedRanges(),
			want: `*nat
:` + string(utiliptables.ChainPostrouting) + ` - [0:0]
:` + string(masqChain) + ` - [0:0]
-A ` + string(utiliptables.ChainPostrouting) + ` -m comment --comment ` +
				fmt.Sprintf(postRoutingMasqChainCommentFormat, masqChain) + ` -m addrtype ! --dst-type LOCAL -j ` + string(masqChain) + `
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 169.254.0.0/16 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 10.0.0.0/8 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 172.16.0.0/12 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 192.168.0.0/16 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 100.64.0.0/10 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 192.0.0.0/24 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 192.0.2.0/24 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 192.88.99.0/24 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 198.18.0.0/15 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 198.51.100.0/24 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 203.0.113.0/24 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 240.0.0.0/4 -j RETURN
-A ` + string(masqChain) + ` ` + masqRuleComment + ` -j MASQUERADE
COMMIT
`,
		},
		{
			desc: "config has ipv4 and ipv6 non masquerade cidr",
			cfg: &MasqConfig{
				NonMasqueradeCIDRs: []string{
					"10.244.0.0/16",
					"fc00::/7",
				},
			},
			want: `*nat
:` + string(utiliptables.ChainPostrouting) + ` - [0:0]
:` + string(masqChain) + ` - [0:0]
-A ` + string(utiliptables.ChainPostrouting) + ` -m comment --comment ` +
				fmt.Sprintf(postRoutingMasqChainCommentFormat, masqChain) + ` -m addrtype ! --dst-type LOCAL -j ` + string(masqChain) + `
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 169.254.0.0/16 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d 10.244.0.0/16 -j RETURN
-A ` + string(masqChain) + ` ` + masqRuleComment + ` -j MASQUERADE
COMMIT
`,
		},
	}

	for _, tt := range syncMasqRulesTests {
		t.Run(tt.desc, func(t *testing.T) {
			m := NewFakeMasqDaemon()
			m.config = tt.cfg
			err := m.syncMasqRules()
			if err != nil {
				t.Errorf("syncMasqRules failed, error: %v", err)
			}
			fipt, ok := m.iptables.(*iptest.FakeIPTables)
			if !ok {
				t.Errorf("MasqDaemon wasn't using the expected iptables mock")
			}
			buf := bytes.NewBuffer(nil)
			if err := fipt.SaveInto("nat", buf); err != nil {
				t.Errorf("fake iptables SaveInto failed, error: %s", err)
			}
			if buf.String() != string(tt.want) {
				t.Errorf("syncMasqRules wrote %q, want %q", buf.String(), tt.want)
			}
		})
	}
}

// tests MasqDaemon.syncMasqRulesIPv6
func TestSyncMasqRulesIPv6(t *testing.T) {
	var syncMasqRulesIPv6Tests = []struct {
		desc string      // human readable description of the test
		cfg  *MasqConfig // Masq configuration to use
		err  error       // expected error, if any. If nil, no error expected
		want string      // String expected to be sent to iptables-restore
	}{
		{
			desc: "empty config",
			cfg:  &MasqConfig{},
			want: `*nat
:` + string(utiliptables.ChainPostrouting) + ` - [0:0]
:` + string(masqChain) + ` - [0:0]
-A ` + string(utiliptables.ChainPostrouting) + ` -m comment --comment ` +
				fmt.Sprintf(postRoutingMasqChainCommentFormat, masqChain) + ` -m addrtype ! --dst-type LOCAL -j ` + string(masqChain) + `
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d fe80::/10 -j RETURN
-A ` + string(masqChain) + ` ` + masqRuleComment + ` -j MASQUERADE
COMMIT
`,
		},
		{
			desc: "config has ipv4 and ipv6 non masquerade cidr",
			cfg: &MasqConfig{
				NonMasqueradeCIDRs: []string{
					"10.244.0.0/16",
					"fc00::/7",
				},
			},
			want: `*nat
:` + string(utiliptables.ChainPostrouting) + ` - [0:0]
:` + string(masqChain) + ` - [0:0]
-A ` + string(utiliptables.ChainPostrouting) + ` -m comment --comment ` +
				fmt.Sprintf(postRoutingMasqChainCommentFormat, masqChain) + ` -m addrtype ! --dst-type LOCAL -j ` + string(masqChain) + `
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d fe80::/10 -j RETURN
-A ` + string(masqChain) + ` ` + nonMasqRuleComment + ` -d fc00::/7 -j RETURN
-A ` + string(masqChain) + ` ` + masqRuleComment + ` -j MASQUERADE
COMMIT
`,
		},
		{
			desc: "config has masqLinkLocalIPv6: true",
			cfg:  &MasqConfig{MasqLinkLocalIPv6: true},
			want: `*nat
:` + string(utiliptables.ChainPostrouting) + ` - [0:0]
:` + string(masqChain) + ` - [0:0]
-A ` + string(utiliptables.ChainPostrouting) + ` -m comment --comment ` +
				fmt.Sprintf(postRoutingMasqChainCommentFormat, masqChain) + ` -m addrtype ! --dst-type LOCAL -j ` + string(masqChain) + `
-A ` + string(masqChain) + ` ` + masqRuleComment + ` -j MASQUERADE
COMMIT
`,
		},
	}

	for _, tt := range syncMasqRulesIPv6Tests {
		t.Run(tt.desc, func(t *testing.T) {
			_ = flag.Set("enable-ipv6", "true")
			m := NewFakeMasqDaemon()
			m.config = tt.cfg
			err := m.syncMasqRulesIPv6()
			if err != nil {
				t.Errorf("syncMasqRules failed, error: %v", err)
			}
			fipt6, ok := m.ip6tables.(*iptest.FakeIPTables)
			if !ok {
				t.Errorf("MasqDaemon wasn't using the expected iptables mock")
			}
			buf := bytes.NewBuffer(nil)
			if err := fipt6.SaveInto("nat", buf); err != nil {
				t.Errorf("fake iptables SaveInto failed, error: %s", err)
			}
			if buf.String() != tt.want {
				t.Errorf("syncMasqRulesIPv6 wrote %q, want %q", buf.String(), tt.want)
			}
		})
	}
}

// TODO(mtaufen): switch to an iptables mock that allows us to check the results of EnsureRule
// tests m.ensurePostroutingJump
func TestEnsurePostroutingJump(t *testing.T) {
	m := NewFakeMasqDaemon()
	if err := m.ensurePostroutingJump(m.iptables, false); err != nil {
		t.Errorf("error: %v", err)
	}
}

// tests writeNonMasqRule
func TestWriteNonMasqRule(t *testing.T) {
	var writeNonMasqRuleTests = []struct {
		desc string
		cidr string
		want string
	}{
		{
			desc: "with ipv4 non masquerade cidr",
			cidr: "10.0.0.0/8",
			want: string(utiliptables.Append) + " " + string(masqChain) +
				` -m comment --comment "ip-masq-agent: local traffic is not subject to MASQUERADE"` +
				" -d 10.0.0.0/8 -j RETURN\n",
		},
		{
			desc: "with ipv6 non masquerade cidr",
			cidr: "fc00::/7",
			want: string(utiliptables.Append) + " " + string(masqChain) +
				` -m comment --comment "ip-masq-agent: local traffic is not subject to MASQUERADE"` +
				" -d fc00::/7 -j RETURN\n",
		},
	}

	for _, tt := range writeNonMasqRuleTests {
		t.Run(tt.desc, func(t *testing.T) {
			lines := bytes.NewBuffer(nil)
			writeNonMasqRule(lines, tt.cidr)

			s, err := lines.ReadString('\n')
			if err != nil {
				t.Error("writeRule did not append a newline")
			}
			if s != tt.want {
				t.Errorf("writeNonMasqRule(lines, "+tt.cidr+"):\n   got: %q\n  want: %q", s, tt.want)
			}
		})
	}
}

// tests writeRule
func TestWriteRule(t *testing.T) {
	lines := bytes.NewBuffer(nil)
	want := string(utiliptables.Append) + " " + string(masqChain) +
		" -m comment --comment \"test writing a rule\"\n"
	writeRule(lines, utiliptables.Append, masqChain, "-m", "comment", "--comment", `"test writing a rule"`)

	s, err := lines.ReadString('\n')
	if err != nil {
		t.Error("writeRule did not append a newline")
	}
	if s != want {
		t.Errorf("writeRule(lines, pos, chain, \"-m\", \"comment\", \"--comment\", `\"test writing a rule\"`) wrote %q, want %q", s, want)
	}
}

// tests writeLine
func TestWriteLine(t *testing.T) {
	lines := bytes.NewBuffer(nil)
	want := "a b c\n"

	writeLine(lines, "a", "b", "c")

	s, err := lines.ReadString('\n')
	if err != nil {
		t.Error("writeLine did not append a newline")
	}
	if s != want {
		t.Errorf("writeLine(lines, \"a\", \"b\", \"c\") wrote %q, want %q", s, want)
	}
}

// convert error to string, while also handling nil errors
func errorToString(err error) string {
	if err == nil {
		return "nil error"
	}
	return fmt.Sprintf("error %q", err.Error())
}

// tests merge both full
func TestMerge(t *testing.T) {
	c := EmptyMasqConfig()

	c1 := &MasqConfig{
		NonMasqueradeCIDRs: []string{"155.128.0.0/9", "10.240.0.0/16", "180.132.128.0/18", "3.3.3.0/24"},
		MasqLinkLocal:      false,
		MasqLinkLocalIPv6:  true,
	}

	want := &MasqConfig{
		NonMasqueradeCIDRs: []string{"155.128.0.0/9", "10.240.0.0/16", "180.132.128.0/18", "3.3.3.0/24"},
		MasqLinkLocal:      false,
		MasqLinkLocalIPv6:  true,
	}

	c.merge(c1)
	if !c.equals(want) {
		t.Errorf("c.merge(c1) wrote %v, want %v", c, want)
	}

	c2 := &MasqConfig{
		NonMasqueradeCIDRs: []string{"1.0.0.0/8", "2.2.0.0/16", "3.3.3.0/24"},
		MasqLinkLocal:      true,
		MasqLinkLocalIPv6:  false,
	}

	want = &MasqConfig{
		NonMasqueradeCIDRs: []string{"155.128.0.0/9", "10.240.0.0/16", "180.132.128.0/18", "3.3.3.0/24", "1.0.0.0/8", "2.2.0.0/16"},
		MasqLinkLocal:      true,
		MasqLinkLocalIPv6:  true,
	}

	c.merge(c2)
	if !c.equals(want) {
		t.Errorf("c.merge(c2) wrote %v, want %v", c, want)
	}
}

// tests merge handling missing fields
func TestMergeIncomplete(t *testing.T) {
	c := EmptyMasqConfig()

	c1 := &MasqConfig{
		NonMasqueradeCIDRs: []string{"10.128.0.192/26", "100.16.0.0/12"},
	}

	c.merge(c1)

	want := &MasqConfig{
		NonMasqueradeCIDRs: []string{"10.128.0.192/26", "100.16.0.0/12"},
		MasqLinkLocal:      false,
		MasqLinkLocalIPv6:  false,
	}

	c.merge(c1)
	if !c.equals(want) {
		t.Errorf("c.merge(c1) [missing fields] wrote %v, want %v", c, want)
	}

	c2 := &MasqConfig{
		MasqLinkLocal: true,
	}

	want = &MasqConfig{
		NonMasqueradeCIDRs: []string{"10.128.0.192/26", "100.16.0.0/12"},
		MasqLinkLocal:      true,
		MasqLinkLocalIPv6:  false,
	}

	c.merge(c2)
	if !c.equals(want) {
		t.Errorf("c.merge(c2) [missing fields] wrote %v, want %v", c, want)
	}
}

func (c *MasqConfig) equals(newConfig *MasqConfig) bool {
	return slicesEqual(c.NonMasqueradeCIDRs, newConfig.NonMasqueradeCIDRs) &&
		c.MasqLinkLocal == newConfig.MasqLinkLocal &&
		c.MasqLinkLocalIPv6 == newConfig.MasqLinkLocalIPv6
}

// Ignore ordering, just check if size and elements are the same
func slicesEqual(x, y []string) bool {
	if len(x) != len(y) {
		return false
	}

	xMap := make(map[string]int)
	yMap := make(map[string]int)

	for _, xElem := range x {
		xMap[xElem]++
	}
	for _, yElem := range y {
		yMap[yElem]++
	}

	for xMapKey, xMapVal := range xMap {
		if yMap[xMapKey] != xMapVal {
			return false
		}
	}
	return true
}

// --- Atomic validate-then-apply refresh semantics -------------------------------------

func validConfigFile(name, cidr string) fakefs.File {
	return fakefs.File{
		Name: name,
		Path: configPath,
		Content: fmt.Sprintf(`
nonMasqueradeCIDRs:
  - %s
`, cidr),
	}
}

func validDualStackFiles(cidr4, cidr6 string) []fakefs.File {
	return []fakefs.File{{
		Name: configFilePrefix + "-v4",
		Path: configPath,
		Content: fmt.Sprintf(`
nonMasqueradeCIDRs:
  - %s
`, cidr4),
	}, {
		Name: configFilePrefix + "-v6",
		Path: configPath,
		Content: fmt.Sprintf(`
nonMasqueradeCIDRs:
  - %s
`, cidr6),
	}}
}

func saveNat(t *testing.T, ipt utiliptables.Interface) string {
	t.Helper()
	saver, ok := ipt.(natSaver)
	if !ok {
		t.Fatalf("given iptables %T cannot SaveInto", ipt)
	}
	buf := bytes.NewBuffer(nil)
	if err := saver.SaveInto("nat", buf); err != nil {
		t.Fatalf("SaveInto failed: %v", err)
	}
	return buf.String()
}

// TestRefreshOnceAppliesNewConfigToBothFamilies proves a healthy round writes
// both iptables and ip6tables from the same configuration snapshot.
func TestRefreshOnceAppliesNewConfigToBothFamilies(t *testing.T) {
	_ = flag.Set("enable-ipv6", "true")
	m := NewFakeMasqDaemon()
	m.fs = &fakefs.MutatingFS{}
	m.fs.(*fakefs.MutatingFS).SetFiles(validDualStackFiles("10.0.0.0/8", "fc00::/7"))

	if err := m.refreshOnce(); err != nil {
		t.Fatalf("refreshOnce returned error: %v", err)
	}

	v4 := saveNat(t, m.iptables)
	v6 := saveNat(t, m.ip6tables)
	if !strings.Contains(v4, "-d 10.0.0.0/8 -j RETURN") {
		t.Errorf("IPv4 rules missing the configured CIDR:\n%s", v4)
	}
	if strings.Contains(v4, "fc00::/7") {
		t.Errorf("IPv4 rules unexpectedly contain an IPv6 CIDR:\n%s", v4)
	}
	if !strings.Contains(v6, "-d fc00::/7 -j RETURN") {
		t.Errorf("IPv6 rules missing the configured CIDR:\n%s", v6)
	}
	if strings.Contains(v6, "10.0.0.0/8") {
		t.Errorf("IPv6 rules unexpectedly contain an IPv4 CIDR:\n%s", v6)
	}
	if !slicesEqual(m.config.NonMasqueradeCIDRs, []string{"10.0.0.0/8", "fc00::/7"}) {
		t.Errorf("active config = %v, want both CIDRs", m.config.NonMasqueradeCIDRs)
	}
}

// TestRefreshOnceInvalidConfigKeepsPreviousRulesAndLives covers the headline
// failure mode: a half-written / illegal config file must not kill the daemon,
// must leave the previously applied rules untouched, and must log the specific
// file and reason. Recovery on a later round must converge automatically.
func TestRefreshOnceInvalidConfigKeepsPreviousRulesAndLives(t *testing.T) {
	_ = flag.Set("enable-ipv6", "true")
	mut := &fakefs.MutatingFS{}
	m := NewFakeMasqDaemon()
	m.fs = mut

	// Round 1: a healthy configuration is applied to both families.
	mut.SetFiles(validDualStackFiles("10.0.0.0/8", "fc00::/7"))
	if err := m.refreshOnce(); err != nil {
		t.Fatalf("initial refreshOnce returned error: %v", err)
	}
	oldV4 := saveNat(t, m.iptables)
	oldV6 := saveNat(t, m.ip6tables)
	oldConfig := *m.config

	logs := captureLogs(t)

	badCases := []struct {
		desc  string
		files []fakefs.File
		log   string
	}{
		{
			desc: "illegal CIDR",
			files: []fakefs.File{validConfigFile(configFilePrefix+"-good", "10.0.0.0/8"), {
				Name:    configFilePrefix + "-bad",
				Path:    configPath,
				Content: "nonMasqueradeCIDRs:\n  - not-a-cidr\n",
			}},
			log: "ip-masq-bad",
		},
		{
			desc: "truncated YAML",
			files: []fakefs.File{{
				Name:    configFilePrefix + "-truncated",
				Path:    configPath,
				Content: "nonMasqueradeCIDRs:\n  - 10.0.0.0/8\n  -",
			}},
			log: "ip-masq-truncated",
		},
		{
			desc: "malformed JSON",
			files: []fakefs.File{{
				Name:    configFilePrefix + "-broken-json",
				Path:    configPath,
				Content: `{"nonMasqueradeCIDRs": [`,
			}},
			log: "ip-masq-broken-json",
		},
	}

	for _, bc := range badCases {
		t.Run(bc.desc, func(t *testing.T) {
			logs.Reset()
			mut.SetFiles(bc.files)

			// The daemon must return an error rather than exit, and must keep
			// running: calling it repeatedly (as the loop does) must keep failing
			// safely while the bad file is present.
			for i := 0; i < 2; i++ {
				if err := m.refreshOnce(); err == nil {
					t.Fatalf("refreshOnce with %s succeeded, want error", bc.desc)
				}
			}

			if got := saveNat(t, m.iptables); got != oldV4 {
				t.Errorf("IPv4 rules changed under invalid config:\n got: %q\nwant: %q", got, oldV4)
			}
			if got := saveNat(t, m.ip6tables); got != oldV6 {
				t.Errorf("IPv6 rules changed under invalid config:\n got: %q\nwant: %q", got, oldV6)
			}
			if !m.config.equals(&oldConfig) {
				t.Errorf("active config changed under invalid config: got %+v, want %+v", m.config, oldConfig)
			}
			gotLogs := logs.String()
			if !strings.Contains(gotLogs, bc.log) {
				t.Errorf("log does not name the offending file %q:\n%s", bc.log, gotLogs)
			}
			if !strings.Contains(gotLogs, "keeping the previously applied configuration") {
				t.Errorf("log does not explain that the previous configuration is retained:\n%s", gotLogs)
			}
		})
	}

	// Recovery: once the files are valid again the very next round converges.
	mut.SetFiles(validDualStackFiles("172.16.0.0/12", "fd00::/16"))
	if err := m.refreshOnce(); err != nil {
		t.Fatalf("recovery refreshOnce returned error: %v", err)
	}
	newV4 := saveNat(t, m.iptables)
	newV6 := saveNat(t, m.ip6tables)
	if !strings.Contains(newV4, "-d 172.16.0.0/12 -j RETURN") || strings.Contains(newV4, "10.0.0.0/8") {
		t.Errorf("IPv4 rules did not converge to the recovered config:\n%s", newV4)
	}
	if !strings.Contains(newV6, "-d fd00::/16 -j RETURN") || strings.Contains(newV6, "fc00::/7") {
		t.Errorf("IPv6 rules did not converge to the recovered config:\n%s", newV6)
	}
}

// TestRefreshOnceConcurrentDirectoryReplacementNoMixedConfig mutates the
// config directory in the middle of a read. The result must be deterministic:
// either one complete view is applied or the round is abandoned and the old
// configuration stays — never a mix of files from different points in time.
func TestRefreshOnceConcurrentDirectoryReplacementNoMixedConfig(t *testing.T) {
	_ = flag.Set("enable-ipv6", "true")
	mut := &fakefs.MutatingFS{}
	m := NewFakeMasqDaemon()
	m.fs = mut

	oldFiles := validDualStackFiles("10.0.0.0/8", "fc00::/7")
	newFiles := validDualStackFiles("172.16.0.0/12", "fd00::/16")
	mut.SetFiles(oldFiles)
	if err := m.refreshOnce(); err != nil {
		t.Fatalf("initial refreshOnce returned error: %v", err)
	}
	oldV4 := saveNat(t, m.iptables)
	oldV6 := saveNat(t, m.ip6tables)

	// Mutate after the first directory listing but before the re-listing: the
	// post-read listing will not match, so the attempt must be rejected.
	mut.SetFiles(newFiles)
	mut.BeforeReadFile = func(name string) {
		mut.BeforeReadFile = nil
		mut.SetFiles(oldFiles)
	}

	logs := captureLogs(t)
	err := m.refreshOnce()
	gotLogs := logs.String()
	if err == nil {
		// A successful round is acceptable only if it applied exactly one whole
		// view; it must never have mixed the two views.
		v4 := saveNat(t, m.iptables)
		v6 := saveNat(t, m.ip6tables)
		applied4 := strings.Contains(v4, "172.16.0.0/12")
		applied6 := strings.Contains(v6, "fd00::/16")
		if applied4 != applied6 {
			t.Fatalf("families diverged after a mid-read mutation: v4 new=%v, v6 new=%v", applied4, applied6)
		}
	} else {
		if !errors.Is(err, errSnapshotUnstable) {
			t.Fatalf("expected errSnapshotUnstable, got %v", err)
		}
		if saveNat(t, m.iptables) != oldV4 || saveNat(t, m.ip6tables) != oldV6 {
			t.Fatal("rules changed even though the inconsistent round was rejected")
		}
		if !strings.Contains(gotLogs, "keeping the previously applied configuration") {
			t.Errorf("log does not explain retention of the old config:\n%s", gotLogs)
		}
	}

	// Sanity: no mixture can exist in the active config either.
	for _, cidr := range m.config.NonMasqueradeCIDRs {
		switch cidr {
		case "10.0.0.0/8", "fc00::/7", "172.16.0.0/12", "fd00::/16":
		default:
			t.Errorf("unexpected CIDR %q in active config", cidr)
		}
	}
}

// TestLoadConfigRetriesUnstableSnapshotThenConverges verifies the bounded
// retry: a burst of mid-read mutations is retried with fresh snapshots and the
// round succeeds as soon as a stable view is observed.
func TestLoadConfigRetriesUnstableSnapshotThenConverges(t *testing.T) {
	mut := &fakefs.MutatingFS{}
	m := NewFakeMasqDaemon()
	m.fs = mut
	files := []fakefs.File{validConfigFile(configFilePrefix+"-0", "10.0.0.0/8")}
	mut.SetFiles(files)

	// Mutate on the first two attempts, then settle.
	mut.AfterReadDir = func(string) {
		if mut.ReadDirCount() < 4 { // each attempt performs two ReadDir calls
			mut.SetFiles(files)
		} else {
			mut.AfterReadDir = nil
		}
	}

	c, err := m.loadConfig()
	if err != nil {
		t.Fatalf("loadConfig failed to converge: %v", err)
	}
	if !slicesEqual(c.NonMasqueradeCIDRs, []string{"10.0.0.0/8"}) {
		t.Errorf("loadConfig returned %v, want 10.0.0.0/8", c.NonMasqueradeCIDRs)
	}
}

// TestLoadConfigGivesUpAfterBoundedRetries verifies that a directory which
// never stays stable causes the round to be abandoned (not loop forever) while
// the previous configuration remains in place.
func TestLoadConfigGivesUpAfterBoundedRetries(t *testing.T) {
	mut := &fakefs.MutatingFS{}
	m := NewFakeMasqDaemon()
	m.fs = mut
	previous := NewMasqConfigNoReservedRanges()
	m.config = previous
	mut.SetFiles([]fakefs.File{validConfigFile(configFilePrefix+"-0", "10.0.0.0/8")})
	mut.AfterReadDir = func(string) { mut.SetFiles(mut.FilesCopy()) }

	_, err := m.loadConfig()
	if !errors.Is(err, errSnapshotUnstable) {
		t.Fatalf("expected errSnapshotUnstable after exhausting retries, got %v", err)
	}
	if !m.config.equals(previous) {
		t.Errorf("active config changed despite the abandoned round: %+v", m.config)
	}
	if mut.ReadDirCount() != 2*configReadAttempts {
		t.Errorf("ReadDir count = %d, want %d", mut.ReadDirCount(), 2*configReadAttempts)
	}
}

// lockingIPTables serializes access to an underlying fake iptables. The k8s
// fake is not goroutine-safe because production accesses iptables only from the
// single refresh loop; the loop tests observe state from the test goroutine at
// the same time, so they wrap the fake with this lock.
type lockingIPTables struct {
	mu sync.Locker
	utiliptables.Interface
}

func newLockingIPTables(inner utiliptables.Interface, mu sync.Locker) *lockingIPTables {
	return &lockingIPTables{mu: mu, Interface: inner}
}

func (l *lockingIPTables) EnsureChain(table utiliptables.Table, chain utiliptables.Chain) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.Interface.EnsureChain(table, chain)
}

func (l *lockingIPTables) EnsureRule(position utiliptables.RulePosition, table utiliptables.Table, chain utiliptables.Chain, args ...string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.Interface.EnsureRule(position, table, chain, args...)
}

func (l *lockingIPTables) RestoreAll(data []byte, flush utiliptables.FlushFlag, counters utiliptables.RestoreCountersFlag) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.Interface.RestoreAll(data, flush, counters)
}

func (l *lockingIPTables) SaveInto(table utiliptables.Table, buffer *bytes.Buffer) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	saver, ok := l.Interface.(natSaver)
	if !ok {
		return fmt.Errorf("underlying %T cannot SaveInto", l.Interface)
	}
	return saver.SaveInto(table, buffer)
}

// saveNatLocked reads the nat table under the given lock, for loop tests whose
// background goroutine is concurrently writing rules. It reads the underlying
// fake directly to avoid re-entering the wrapper's lock.
func saveNatLocked(t *testing.T, ipt utiliptables.Interface, mu sync.Locker) string {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	locking, ok := ipt.(*lockingIPTables)
	if !ok {
		t.Fatalf("expected *lockingIPTables, got %T", ipt)
	}
	saver, ok := locking.Interface.(natSaver)
	if !ok {
		t.Fatalf("underlying %T cannot SaveInto", locking.Interface)
	}
	buf := bytes.NewBuffer(nil)
	if err := saver.SaveInto("nat", buf); err != nil {
		t.Fatalf("SaveInto failed: %v", err)
	}
	return buf.String()
}

func familyName(ipv6 bool) string {
	if ipv6 {
		return "IPv6"
	}
	return "IPv4"
}

// failingIPTables wraps the fake iptables and injects an error into RestoreAll
// for chosen call numbers, recording every restore payload it sees. It never
// shells out to a real iptables binary.
type failingIPTables struct {
	*iptest.FakeIPTables
	mu       sync.Mutex
	restores [][]byte
	ipv6     bool
	// failCalls holds the 1-indexed RestoreAll call numbers that must fail.
	failCalls map[int]bool
}

func (f *failingIPTables) RestoreAll(data []byte, flush utiliptables.FlushFlag, counters utiliptables.RestoreCountersFlag) error {
	f.mu.Lock()
	call := len(f.restores) + 1
	cp := append([]byte(nil), data...)
	f.restores = append(f.restores, cp)
	shouldFail := f.failCalls[call]
	f.mu.Unlock()
	if shouldFail {
		return fmt.Errorf("injected iptables-restore failure (%s) on call %d", familyName(f.ipv6), call)
	}
	return f.FakeIPTables.RestoreAll(data, flush, counters)
}

func (f *failingIPTables) restoreCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.restores)
}

// TestRefreshOnceIPv4WriteFailureRestoresPreviousRules proves that an
// iptables write failure cannot leave the node with partial new state: the
// previous configuration is restored and remains active.
func TestRefreshOnceIPv4WriteFailureRestoresPreviousRules(t *testing.T) {
	_ = flag.Set("enable-ipv6", "true")
	mut := &fakefs.MutatingFS{}
	m := NewFakeMasqDaemon()
	m.fs = mut

	v4fail := &failingIPTables{FakeIPTables: m.iptables.(*iptest.FakeIPTables)}
	m.iptables = v4fail

	mut.SetFiles(validDualStackFiles("10.0.0.0/8", "fc00::/7"))
	if err := m.refreshOnce(); err != nil {
		t.Fatalf("initial refreshOnce returned error: %v", err)
	}
	oldV4 := saveNat(t, m.iptables)
	oldV6 := saveNat(t, m.ip6tables)
	oldConfig := *m.config

	mut.SetFiles(validDualStackFiles("172.16.0.0/12", "fd00::/16"))
	// The next IPv4 restore (this wrapper's 2nd call) fails; the rollback's
	// restore must succeed to re-establish the previous rules.
	v4fail.failCalls = map[int]bool{2: true}
	logs := captureLogs(t)

	if err := m.refreshOnce(); err == nil {
		t.Fatal("refreshOnce succeeded despite an injected IPv4 restore failure")
	}
	if got := saveNat(t, m.iptables); got != oldV4 {
		t.Errorf("IPv4 rules were not restored to the previous state:\n got: %q\nwant: %q", got, oldV4)
	}
	if got := saveNat(t, m.ip6tables); got != oldV6 {
		t.Errorf("IPv6 rules changed even though IPv4 apply failed:\n got: %q\nwant: %q", got, oldV6)
	}
	if !m.config.equals(&oldConfig) {
		t.Errorf("active config = %+v, want previous %+v", m.config, oldConfig)
	}
	gotLogs := logs.String()
	if !strings.Contains(gotLogs, "failed to write IPv4 masquerade rules") {
		t.Errorf("log does not identify the IPv4 write failure:\n%s", gotLogs)
	}
}

// TestRefreshOnceIPv6WriteFailureRewindsBothFamilies verifies the
// same-snapshot guarantee at the write stage: if IPv6 fails after IPv4 was
// written, IPv4 is rewound to the previous configuration so both families
// match again.
func TestRefreshOnceIPv6WriteFailureRewindsBothFamilies(t *testing.T) {
	_ = flag.Set("enable-ipv6", "true")
	mut := &fakefs.MutatingFS{}
	m := NewFakeMasqDaemon()
	m.fs = mut

	v6fail := &failingIPTables{FakeIPTables: m.ip6tables.(*iptest.FakeIPTables), ipv6: true}
	m.ip6tables = v6fail

	mut.SetFiles(validDualStackFiles("10.0.0.0/8", "fc00::/7"))
	if err := m.refreshOnce(); err != nil {
		t.Fatalf("initial refreshOnce returned error: %v", err)
	}
	oldV4 := saveNat(t, m.iptables)
	oldV6 := saveNat(t, m.ip6tables)
	oldConfig := *m.config

	mut.SetFiles(validDualStackFiles("172.16.0.0/12", "fd00::/16"))
	// The next IPv6 restore (this wrapper's 2nd call) fails; the rollback's
	// restore must succeed.
	v6fail.failCalls = map[int]bool{2: true}
	logs := captureLogs(t)

	if err := m.refreshOnce(); err == nil {
		t.Fatal("refreshOnce succeeded despite an injected IPv6 restore failure")
	}
	if got := saveNat(t, m.iptables); got != oldV4 {
		t.Errorf("IPv4 was not rewound after the IPv6 failure:\n got: %q\nwant: %q", got, oldV4)
	}
	// IPv6's failed RestoreAll is atomic at the fake level, so its dump is the
	// previous rules; the explicit rollback attempt must at least have run.
	if got := saveNat(t, m.ip6tables); got != oldV6 {
		t.Errorf("IPv6 rules drifted after the failed restore:\n got: %q\nwant: %q", got, oldV6)
	}
	if !m.config.equals(&oldConfig) {
		t.Errorf("active config = %+v, want previous %+v", m.config, oldConfig)
	}
	if !strings.Contains(logs.String(), "failed to write IPv6 masquerade rules") {
		t.Errorf("log does not identify the IPv6 write failure:\n%s", logs.String())
	}
}

// TestRunCompletesRoundBeforeExit proves termination does not interrupt a
// refresh round: the loop finishes the full validate-and-apply cycle before
// returning, and it returns cleanly (no fatal exit).
func TestRunCompletesRoundBeforeExit(t *testing.T) {
	_ = flag.Set("enable-ipv6", "true")
	_ = flag.Set("resync-interval", "3600")
	mut := &fakefs.MutatingFS{}
	m := NewFakeMasqDaemon()
	m.fs = mut
	mut.SetFiles(validDualStackFiles("10.0.0.0/8", "fc00::/7"))

	// The loop goroutine and this test both touch the rule fakes; synchronize.
	iptMu := &sync.Mutex{}
	ip6Mu := &sync.Mutex{}
	m.iptables = newLockingIPTables(m.iptables, iptMu)
	m.ip6tables = newLockingIPTables(m.ip6tables, ip6Mu)

	stopCh := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.run(stopCh) }()

	// Wait until the first round's rules are observable, then signal stop. The
	// loop must return nil rather than panic or leave rules half-written.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(saveNatLocked(t, m.iptables, iptMu), "10.0.0.0/8") &&
			strings.Contains(saveNatLocked(t, m.ip6tables, ip6Mu), "fc00::/7") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(stopCh)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned error after stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not shut down after stopCh closed")
	}

	// Rules from the completed round are intact on both families.
	if !strings.Contains(saveNatLocked(t, m.iptables, iptMu), "10.0.0.0/8") {
		t.Error("IPv4 rules missing after shutdown")
	}
	if !strings.Contains(saveNatLocked(t, m.ip6tables, ip6Mu), "fc00::/7") {
		t.Error("IPv6 rules missing after shutdown")
	}
}

// TestRunKeepsRunningAcrossInvalidRounds drives several loop iterations with a
// permanently invalid config, proving the process stays alive and keeps the old
// rules, then recovers when the config becomes valid.
func TestRunKeepsRunningAcrossInvalidRounds(t *testing.T) {
	_ = flag.Set("enable-ipv6", "true")
	_ = flag.Set("resync-interval", "0") // make the loop iterate immediately between rounds
	mut := &fakefs.MutatingFS{}
	m := NewFakeMasqDaemon()
	m.fs = mut
	mut.SetFiles(validDualStackFiles("10.0.0.0/8", "fc00::/7"))

	iptMu := &sync.Mutex{}
	ip6Mu := &sync.Mutex{}
	m.iptables = newLockingIPTables(m.iptables, iptMu)
	m.ip6tables = newLockingIPTables(m.ip6tables, ip6Mu)

	stopCh := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.run(stopCh) }()

	// Let at least one healthy round land.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(saveNatLocked(t, m.iptables, iptMu), "10.0.0.0/8") {
		time.Sleep(10 * time.Millisecond)
	}
	oldV4 := saveNatLocked(t, m.iptables, iptMu)

	// Break the config; the loop must not exit and rules must not drift.
	mut.SetFiles([]fakefs.File{{
		Name: configFilePrefix + "-bad", Path: configPath,
		Content: "nonMasqueradeCIDRs:\n  - garbage-cidr\n",
	}})
	time.Sleep(100 * time.Millisecond)
	if saveNatLocked(t, m.iptables, iptMu) != oldV4 {
		t.Error("IPv4 rules drifted while config was invalid")
	}

	// Fix the config; the next round converges.
	mut.SetFiles(validDualStackFiles("172.16.0.0/12", "fd00::/16"))
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(saveNatLocked(t, m.iptables, iptMu), "172.16.0.0/12") {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(saveNatLocked(t, m.iptables, iptMu), "172.16.0.0/12") {
		t.Error("daemon did not converge after config recovery")
	}
	if !strings.Contains(saveNatLocked(t, m.ip6tables, ip6Mu), "fd00::/16") {
		t.Error("IPv6 did not converge after config recovery")
	}

	close(stopCh)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not shut down")
	}
}
