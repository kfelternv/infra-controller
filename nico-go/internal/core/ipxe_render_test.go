package core

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

const (
	ipxeTestQcowID   = "ea756ddd-add3-5e42-a202-44bfc2d5aac2"
	ipxeTestUbuntuID = "a7850943-e3cd-5e9a-93ca-9e12f52939cc"
	ipxeTestInitrdID = "c4b1d4f6-69ba-5f55-90cd-ab2acd002475"
	ipxeTestWhoamiID = "9bfffafc-4ffa-53b8-b9c4-81d1b01e7257"
	ipxeTestScoutArm = "d88257b0-f40a-5714-a1ed-1cb8f6237b9b"
	ipxeTestScoutX86 = "bbfbd1d9-9a19-5ce0-ba56-65d75eb225a1"

	// The qcow-image template rendered with base_url=http://pxe.local and
	// console=ttyS0,115200, up to and including "image_url=" on the chain line.
	ipxeTestQcowHead = `#!ipxe

# 1. Discover running architecture:
iseq ${buildarch} x86_64 && set arch x86_64 && goto arch_done ||
iseq ${buildarch} arm64 && set arch aarch64 && goto arch_done ||
set arch unknown
:arch_done
echo
echo Identified architecture: ${buildarch} -> ${arch}
# Safety check:
iseq ${arch} unknown && echo "Unsupported architecture." && sleep 5 && exit 1 ||

# 2. Get NICo Core generated reserved values (base URL for local artifacts and console specific to hardware):
set base_url http://pxe.local
set console ttyS0,115200

# 3. Boot qcow-imager with parameters:
chain ${base_url}/internal/${arch}/qcow-imager.efi loglevel=7 console=tty0 pci=realloc=off console=${console} image_url=`

	ipxeTestKernelURL = "http://archive.ubuntu.com/ubuntu/dists/jammy/main/installer-amd64/current/legacy-images/netboot/ubuntu-installer/amd64/linux"
	ipxeTestInitrdURL = "http://archive.ubuntu.com/ubuntu/dists/jammy/main/installer-amd64/current/legacy-images/netboot/ubuntu-installer/amd64/initrd.gz"
	ipxeTestISOURL    = "http://releases.ubuntu.com/22.04/ubuntu-22.04-live-server-amd64.iso"
)

func ipxeTestStr(s string) *string { return &s }

func ipxeTestParams(pairs ...string) []ipxeTemplateParameter {
	out := []ipxeTemplateParameter{}
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, ipxeTemplateParameter{Name: pairs[i], Value: pairs[i+1]})
	}
	return out
}

// ipxeTestArtifact is the Rust tests' artifact(name): CacheAsNeeded, uncached.
func ipxeTestArtifact(name string) ipxeTemplateArtifact {
	return ipxeTemplateArtifact{Name: name, URL: "http://example.com/" + name}
}

func ipxeTestStdReserved() []ipxeTemplateParameter {
	return ipxeTestParams("base_url", "http://pxe.local", "console", "ttyS0,115200")
}

// ipxeTestHashed sets the definition's hash to its computed hash, as the Rust
// tests do before validating or rendering.
func ipxeTestHashed(script ipxeScript) *ipxeScript {
	script.Hash = ipxeScriptHash(&script)
	return &script
}

func ipxeTestKind(err error) (ipxeErrorKind, bool) {
	var scriptErr *ipxeScriptError
	if errors.As(err, &scriptErr) {
		return scriptErr.Kind, true
	}
	return 0, false
}

func TestIpxeTemplatesYAMLMatchesCore(t *testing.T) {
	want, err := os.ReadFile("../../../crates/ipxe-renderer/templates.yaml")
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("crates/ipxe-renderer/templates.yaml not present")
	}
	if err != nil {
		t.Fatal(err)
	}
	if ipxeTemplatesYAML != string(want) {
		t.Fatal("ipxe_templates.yaml differs from crates/ipxe-renderer/templates.yaml; copy it again")
	}
}

func TestIpxeStaticMenuMatchesSource(t *testing.T) {
	want, err := os.ReadFile("../../../pxe/ipxe/local/embed.ipxe")
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("pxe/ipxe/local/embed.ipxe not present")
	}
	if err != nil {
		t.Fatal(err)
	}
	if ipxeStaticMenuTemplate != string(want) {
		t.Fatal("ipxeStaticMenuTemplate differs from pxe/ipxe/local/embed.ipxe; regenerate the constant")
	}
}

// The expected rows were produced independently of the Go parser, with
// python3's yaml module reading crates/ipxe-renderer/templates.yaml; sha256
// is over the template text as that module returned it.
func TestIpxeTemplatesParse(t *testing.T) {
	std := []string{"base_url", "console"}
	want := []struct {
		id, name, description string
		required, reserved    []string
		artifacts             []string
		public                bool
		sha256                string
	}{
		{"ddbf83c0-a753-5fde-96c1-6b74e9c9db10", "raw-ipxe", "Allows for raw iPXE scripting but provides base_url, console and arch variables", []string{"ipxe"}, std, nil, true, "90eb07d0d4821f7f54ea130c7175c4d1cd96a79bc54581894e2fa284fe88a321"},
		{"ea756ddd-add3-5e42-a202-44bfc2d5aac2", "qcow-image", "Generic multi-platform template iPXE script for qcow images", []string{"image_url"}, std, nil, true, "5b8f3d0cd9c125ee69c2e98f611188b714af22a2d2ba10bec21712f1ae76f03c"},
		{"5c7cfa88-6003-5ac0-b4c0-201eb5b28153", "kernel-only", "Boot kernel/EFI without initrd (ESXi, etc.)", []string{"kernel_params"}, std, []string{"kernel"}, true, "fd025d69eb73fccc6cd44275d62b8942149afd2ea9f870ecef701385a9405c24"},
		{"c4b1d4f6-69ba-5f55-90cd-ab2acd002475", "kernel-initrd", "Generic kernel + initrd boot (Ubuntu autoinstall, NKE, BCM scout, etc.)", []string{"kernel_params"}, std, []string{"kernel", "initrd"}, true, "efa1e46a9c544f83ab9acfb7ac3d26ef07acd28fcca53d2f08817fcb980e819b"},
		{"a7850943-e3cd-5e9a-93ca-9e12f52939cc", "ubuntu-autoinstall", "Template for Ubuntu autoinstall", nil, std, []string{"install_iso", "kernel", "initrd"}, true, "7fe4d15dd59b0b2aad1c75dc0b5c6a2dc6aa7fc7b9e47fe3de9ae2b56705321b"},
		{"ecaf197e-d60e-50f8-a598-c844afccc24d", "dgx-os", "Template for DGX OS autoinstall", []string{"force_platform"}, std, []string{"install_iso", "kernel", "initrd", "ai_cfg"}, true, "c499831eef1744848aa123e63b6f3c300c5e5f47bfa0a5d5cea6563b37c8ad83"},
		{"fd4f4413-18c4-5159-8cc0-7a64be5f98b9", "discovery-scout-aarch64-dpu", "Discovery Scout for ARM DPU with initrd", []string{"cli_cmd", "bfnet", "machine_id", "server_uri"}, std, nil, false, "0ae0f1429c5c961ae8c0458358492c0bd822835df2877e5a4adbe792dad64761"},
		{"d88257b0-f40a-5714-a1ed-1cb8f6237b9b", "discovery-scout-aarch64", "Discovery Scout for ARM Host", []string{"mac", "cli_cmd", "machine_id", "server_uri"}, std, nil, false, "5fcbf2e8099d9b737f7f59cb97c4ef16345e105da7febbb8a95e9cbebfa43fd6"},
		{"bbfbd1d9-9a19-5ce0-ba56-65d75eb225a1", "discovery-scout-x86_64", "Discovery Scout for x86_64", []string{"mac", "serial_console", "cli_cmd", "machine_id", "server_uri"}, []string{"base_url"}, nil, false, "f05ed5659eec6d55f1fb8cf194c3608ae440cfd86d81bc41d7d88709ceeef886"},
		{"cfff2862-bb55-55c6-bf66-237b5bcf09b3", "error-instructions", "Error instructions template", []string{"machine_id", "interface_id", "current_state"}, nil, nil, false, "9b8bf12754e74027c49f11d493a4b59e2d1a7fd721e0d312a34917458a85bdba"},
		{"f5dd027a-d3d9-5128-9709-96d2af192aef", "exit-instructions", "Exit instructions template", []string{"machine_id", "interface_id", "current_state"}, nil, nil, false, "6ae2a58e7d3a1e24b6d9849d7fa77f1992bf84bb23446fa35f30ab34a72116a0"},
		{"dd8c8306-9047-5fc0-9c78-3f520bdf7247", "unknown-host", "Unknown host template", []string{"architecture"}, nil, nil, false, "99b98f7a7741ddca70c00e1cab2e2e294bab4ccaacabb3cf3cb74ba67930fa38"},
		{"9bfffafc-4ffa-53b8-b9c4-81d1b01e7257", "whoami", "Who am I iPXE script to print machine information", nil, nil, nil, false, "2bc0677cc752d1965c49903b0f37ee6c30c42be6e57824345585f92839a43326"},
		{"9f1b388e-cf6d-52a2-a20a-19eeeaca2f47", "openshift-coreos", "OpenShift/Assisted Installer - CoreOS live boot with initrd before kernel", []string{"kernel_params"}, std, []string{"initrd", "kernel"}, true, "ac6bcb762e6a83223f7a258ef96966b09a19861f7add11661cc884b7b51c314a"},
		{"7be5f99b-9719-53cb-9733-7d674c02e887", "chain-efi", "Chain to arbitrary EFI binary (firmware update, custom loader, etc.)", []string{"efi_url"}, std, nil, true, "3f151305441e8ab96f309de17f2fcf6250568dacc5f3dc76643b7586463abe87"},
		{"d38ae593-8f92-5869-9605-e6d8b2359e7d", "loader-rootfs", "Chain loader.efi with newrootfs (custom root filesystem)", []string{"loader_url", "newrootfs_url"}, std, nil, true, "2a89ecbed48d1c98a3acb9d680cde588e9c22194f7df4ec635a45f99163786ac"},
		{"2d2e5533-b2dc-5d7a-9754-bb85ff7dc33b", "ipxe-shell", "Drop into iPXE shell for debugging", nil, nil, nil, false, "fae34639a98f76d72d6155eacbaab90c4e67589d2adea5aefb298d83bef101ea"},
		{"c816a939-0993-5ebf-82dd-5227ad215703", "carbide-menu-static-ipxe", "NICo Menu", nil, nil, nil, true, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
	}

	got, err := ipxeParseTemplatesYAML(ipxeTemplatesYAML)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("parsed %d templates, want %d", len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		sum := sha256.Sum256([]byte(g.Template))
		if g.ID != w.id || g.Name != w.name || g.Description != w.description || g.Public != w.public ||
			!reflect.DeepEqual(g.RequiredParams, w.required) || !reflect.DeepEqual(g.ReservedParams, w.reserved) ||
			!reflect.DeepEqual(g.RequiredArtifacts, w.artifacts) || hex.EncodeToString(sum[:]) != w.sha256 {
			t.Errorf("template %d (%s):\n got %+v (template sha256 %x)\nwant %+v", i, w.name, g, sum, w)
		}
	}

	// Exact script text, typed from templates.yaml.
	texts := map[string]string{
		"raw-ipxe": `#!ipxe

# 1. Discover running architecture:
iseq ${buildarch} x86_64 && set arch x86_64 && goto arch_done ||
iseq ${buildarch} arm64 && set arch aarch64 && goto arch_done ||
set arch unknown
:arch_done
echo
echo Identified architecture: ${buildarch} -> ${arch}
# Safety check:
iseq ${arch} unknown && echo "Unsupported architecture." && sleep 5 && exit 1 ||

# 2. Get NICo Core generated reserved values (base URL for local artifacts and console specific to hardware):
set base_url {{base_url}}
set console {{console}}

# 3. Insert raw iPXE:
{{ipxe}}
`,
		"kernel-only": `#!ipxe
set base_url {{base_url}}
set console {{console}}

kernel {{kernel}} {{kernel_params}} {{extra}}
boot
`,
		"discovery-scout-x86_64": `#!ipxe
clear scout-pxe-argument ||
{{scout_pxe_fallback}}
isset ${nico-discovered-pxe-url} && set scout-pxe-argument pxe_uri=${nico-discovered-pxe-url} ||
kernel {{base_url}}/internal/x86_64/scout.efi mac={{mac}} console=tty0 console={{serial_console}} pci=realloc=off iommu=off cli_cmd={{cli_cmd}} machine_id={{machine_id}} server_uri={{server_uri}} ds=nocloud;s=${scout-cloudinit-url} {{extra}} ${scout-pxe-argument} ||
boot ||
`,
		"ipxe-shell":               "#!ipxe\nshell\n",
		"carbide-menu-static-ipxe": "",
	}
	seen := 0
	for _, g := range got {
		if text, ok := texts[g.Name]; ok {
			seen++
			if g.Template != text {
				t.Errorf("%s template text:\n got %q\nwant %q", g.Name, g.Template, text)
			}
		}
	}
	if seen != len(texts) {
		t.Errorf("checked %d template texts, want %d", seen, len(texts))
	}
}

func TestIpxeDefaultRendererTemplates(t *testing.T) {
	renderer := ipxeDefaultRenderer()
	if len(renderer.templates) != 18 {
		t.Fatalf("%d templates, want 18", len(renderer.templates))
	}
	// DefaultIpxeScriptRenderer::new swaps in the embedded menu script.
	menu := renderer.templateByID(ipxeStaticMenuTemplateID)
	if menu == nil || menu.Name != "carbide-menu-static-ipxe" || menu.Template != ipxeStaticMenuTemplate {
		t.Fatalf("static menu template not populated: %+v", menu)
	}
	if !strings.HasPrefix(ipxeStaticMenuTemplate, "#!ipxe\n") {
		t.Fatalf("menu script does not start with #!ipxe")
	}
	if qcow := renderer.templateByName("qcow-image"); qcow == nil || qcow.ID != ipxeTestQcowID {
		t.Fatalf("templateByName(qcow-image) = %+v", qcow)
	}
	if renderer.templateByName("nonexistent") != nil {
		t.Fatal("templateByName(nonexistent) found a template")
	}

	cases := []struct {
		id   string
		want []string
		ok   bool
	}{
		{ipxeTestQcowID, []string{"base_url", "console"}, true},
		{ipxeTestScoutX86, []string{"base_url"}, true},
		{ipxeTestWhoamiID, []string{}, true},
		{ipxeStaticMenuTemplateID, []string{}, true},
		{"00000000-0000-0000-0000-000000000000", nil, false},
		{"qcow-image", nil, false}, // names are not ids
	}
	for _, c := range cases {
		got, ok := ipxeTemplateReservedParams(c.id)
		if ok != c.ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("ipxeTemplateReservedParams(%q) = %#v, %v; want %#v, %v", c.id, got, ok, c.want, c.ok)
		}
	}
}

func TestIpxeTemplatesYAMLRejectsUnexpected(t *testing.T) {
	const head = "templates:\n  - id: a\n    name: n\n    description: d\n"
	cases := []struct {
		scenario, yaml, wantErr string
	}{
		{"no templates key", "other:\n", "line 1: expected `templates:`"},
		{"empty document", "", "line 1: expected `templates:`"},
		{"empty list", "templates:\n", "no templates"},
		{"unknown key", head + "    template: x\n    colour: red\n", "line 6: unknown key `colour`"},
		{"duplicate key", head + "    name: again\n    template: x\n", "line 5: duplicate key `name`"},
		{"scope and visibility", head + "    template: x\n    scope: public\n    visibility: public\n", "line 7: duplicate key `visibility`"},
		{"missing template", head, "is missing `template`"},
		{"missing description", "templates:\n  - id: a\n    name: n\n    template: x\n", "is missing `description`"},
		{"unknown visibility", head + "    template: x\n    visibility: tenant\n", "line 6: unknown visibility \"tenant\""},
		{"flow sequence", head + "    template: x\n    required_params: [a, b]\n", "line 6: `required_params` must be a block sequence"},
		{"empty sequence", head + "    template: x\n    required_params:\n", "line 6: `required_params` has no items"},
		{"folded block scalar", head + "    template: >\n      x\n", "line 5: `template`: unsupported plain scalar \">\""},
		{"strip block scalar", head + "    template: |-\n      x\n", "line 5: `template`: unsupported plain scalar \"|-\""},
		{"empty block scalar", head + "    template: |\n    visibility: public\n", "line 6: block scalar is not indented deeper than its key"},
		{"block scalar dedent", head + "    template: |\n        x\n      y\n", "line 7: block scalar line is indented less than its first line"},
		{"trailing comment", head + "    template: x # note\n", "line 5: `template`: unsupported plain scalar \"x # note\""},
		{"mapping in scalar", "templates:\n  - id: a: b\n", "line 2: `id`: unsupported plain scalar \"a: b\""},
		{"single-quoted scalar", "templates:\n  - id: 'a'\n", "line 2: `id`: unsupported plain scalar \"'a'\""},
		{"escaped double-quoted scalar", "templates:\n  - id: \"a\\n\"\n", "line 2: `id`: unsupported double-quoted string"},
		{"empty scalar", "templates:\n  - id:\n", "line 2: `id`: empty value"},
		{"tab", "templates:\n  - id: a\tb\n", "line 2: tab or carriage return"},
		{"crlf", "templates:\r\n", "line 1: tab or carriage return"},
		{"trailing space", "templates:\n  - id: a \n", "line 2: trailing space"},
		{"wrong item indent", "templates:\n- id: a\n", "line 2: unexpected line \"- id: a\""},
		{"wrong key indent", "templates:\n  - id: a\n   name: n\n", "line 3: unexpected line"},
		{"key before item", "templates:\n    name: n\n", "line 2: unexpected line"},
		{"second document key", head + "    template: x\nmore:\n", "line 6: unexpected line \"more:\""},
	}
	for _, c := range cases {
		t.Run(c.scenario, func(t *testing.T) {
			got, err := ipxeParseTemplatesYAML(c.yaml)
			if err == nil {
				t.Fatalf("parsed %+v, want error containing %q", got, c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("error %q does not contain %q", err, c.wantErr)
			}
		})
	}

	// Duplicate ids and names are rejected when the renderer is built.
	const dup = "templates:\n  - id: a\n    name: n\n    description: d\n    template: x\n  - id: %s\n    name: %s\n    description: d\n    template: x\n"
	for _, c := range []struct{ id, name, wantErr string }{
		{"a", "m", `duplicate template id "a"`},
		{"b", "n", `duplicate template name "n"`},
	} {
		yaml := strings.Replace(strings.Replace(dup, "%s", c.id, 1), "%s", c.name, 1)
		if _, err := ipxeNewRenderer(yaml); err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("ipxeNewRenderer with id %s name %s: error %v, want %q", c.id, c.name, err, c.wantErr)
		}
	}

	// What the subset does accept, beyond the shapes in templates.yaml.
	got, err := ipxeParseTemplatesYAML("# c\n\ntemplates:\n  # c\n  - id: \"a\"\n    scope: public\n    name: n\n    description: d (x, y)\n    required_params:\n      # c\n      - p\n\n      - q\n    template: |\n      one\n        two\n\n      # three\n\n\n")
	want := []ipxeTemplate{{ID: "a", Name: "n", Description: "d (x, y)", Public: true, RequiredParams: []string{"p", "q"}, Template: "one\n  two\n\n# three\n"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v\nwant %+v", got, err, want)
	}
}

// Rust: resolve_artifact_url_selects_per_cache_strategy.
func TestIpxeResolveArtifactURL(t *testing.T) {
	cached := ipxeTestStr("http://cache/url")
	cases := []struct {
		scenario string
		strategy int
		cached   *string
		want     string
		wantErr  string
	}{
		{"CacheAsNeeded prefers the cached URL", ipxeCacheAsNeeded, cached, "http://cache/url", ""},
		{"CacheAsNeeded falls back to the remote URL", ipxeCacheAsNeeded, nil, "http://remote/url", ""},
		{"RemoteOnly always uses the remote URL, ignoring the cache", ipxeRemoteOnly, cached, "http://remote/url", ""},
		{"RemoteOnly uses the remote URL when uncached", ipxeRemoteOnly, nil, "http://remote/url", ""},
		{"LocalOnly uses artifact.url directly, ignoring cached_url", ipxeLocalOnly, cached, "http://remote/url", ""},
		{"LocalOnly uses artifact.url when uncached", ipxeLocalOnly, nil, "http://remote/url", ""},
		{"CachedOnly uses the cached URL when present", ipxeCachedOnly, cached, "http://cache/url", ""},
		{"CachedOnly fails when no cached URL is available", ipxeCachedOnly, nil, "", "artifact 'artifact' has cache_strategy CachedOnly but no cached_url is available"},
		{"a strategy outside the Rust enum is an error", 4, cached, "", "artifact 'artifact' has unknown cache strategy 4"},
	}
	for _, c := range cases {
		t.Run(c.scenario, func(t *testing.T) {
			got, err := ipxeResolveArtifactURL(&ipxeTemplateArtifact{
				Name: "artifact", URL: "http://remote/url", CacheStrategy: c.strategy, CachedURL: c.cached,
			})
			if c.wantErr != "" {
				if err == nil || err.Error() != c.wantErr {
					t.Fatalf("error %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
	// The numbering the caller maps from JSON.
	if ipxeCacheAsNeeded != 0 || ipxeLocalOnly != 1 || ipxeCachedOnly != 2 || ipxeRemoteOnly != 3 {
		t.Fatal("cache strategy numbering changed")
	}
}

func TestIpxeScriptHash(t *testing.T) {
	// Golden values are sha256 over the concatenation the Rust hash() feeds its
	// hasher, computed with python3 hashlib.
	base := ipxeScript{Name: "Test OS", TemplateID: ipxeTestQcowID, Hash: "placeholder",
		Parameters: ipxeTestParams("image_url", "http://example.com/image.qcow2")}
	const baseHash = "b88217a74fd866095487ff24c90d3788293df472ef903314a26c7437cd25cb09"
	if got := ipxeScriptHash(&base); got != baseHash {
		t.Errorf("hash = %s, want %s", got, baseHash)
	}
	// sha256(id) alone: no parameters, no artifacts.
	if got := ipxeScriptHash(&ipxeScript{TemplateID: ipxeTestQcowID}); got != "3a3cb8fe25c061f5f5a31316c37a4886c930625fcf5cece6a6f6475e7ffc0dab" {
		t.Errorf("empty definition hash = %s", got)
	}
	// Lowercased id and names, sort by (lowercase name, value|url), optional
	// artifact fields in sha, auth_type, auth_token order:
	// id a2 a9 b1 | b http://u1 S T K | kernel http://u0 | kernel http://u2 Z
	full := ipxeScript{
		TemplateID: "A7850943-E3CD-5E9A-93CA-9E12F52939CC",
		Parameters: ipxeTestParams("b", "1", "A", "9", "a", "2"),
		Artifacts: []ipxeTemplateArtifact{
			{Name: "kernel", URL: "http://u2", SHA: ipxeTestStr("Z")},
			{Name: "B", URL: "http://u1", SHA: ipxeTestStr("S"), AuthType: ipxeTestStr("T"), AuthToken: ipxeTestStr("K")},
			{Name: "KERNEL", URL: "http://u0"},
		},
	}
	const fullHash = "56be1ce343aae1c0bc7bfc20b9463634b4a96262b507da49c6cf5c367084214a"
	if got := ipxeScriptHash(&full); got != fullHash {
		t.Errorf("full hash = %s, want %s", got, fullHash)
	}
	if full.Parameters[0].Name != "b" || full.Artifacts[0].URL != "http://u2" {
		t.Error("hashing reordered the definition")
	}

	same := []struct {
		scenario string
		mutate   func(*ipxeScript)
	}{
		{"parameter name case", func(s *ipxeScript) { s.Parameters[0].Name = "IMAGE_URL" }},
		{"name, description, tenant, hash field", func(s *ipxeScript) {
			s.Name, s.Hash, s.Description, s.TenantID = "x", "y", ipxeTestStr("d"), ipxeTestStr("t")
		}},
	}
	for _, c := range same {
		script := base
		script.Parameters = append([]ipxeTemplateParameter{}, base.Parameters...)
		c.mutate(&script)
		if got := ipxeScriptHash(&script); got != baseHash {
			t.Errorf("%s changed the hash to %s", c.scenario, got)
		}
	}
	changed := base
	changed.Parameters = ipxeTestParams("image_url", "http://example.com/different.qcow2")
	if ipxeScriptHash(&changed) == baseHash {
		t.Error("a different parameter value kept the hash")
	}

	// cache_strategy and cached_url are excluded; order is irrelevant.
	reordered := full
	reordered.Parameters = ipxeTestParams("a", "2", "b", "1", "a", "9")
	reordered.Artifacts = []ipxeTemplateArtifact{
		{Name: "kernel", URL: "http://u0", CacheStrategy: ipxeRemoteOnly},
		{Name: "b", URL: "http://u1", SHA: ipxeTestStr("S"), AuthType: ipxeTestStr("T"), AuthToken: ipxeTestStr("K"), CachedURL: ipxeTestStr("http://cache")},
		{Name: "kernel", URL: "http://u2", SHA: ipxeTestStr("Z"), CacheStrategy: ipxeCachedOnly},
	}
	if got := ipxeScriptHash(&reordered); got != fullHash {
		t.Errorf("reordered definition hash = %s, want %s", got, fullHash)
	}
	// A duplicate parameter is hashed, not collapsed.
	dup := base
	dup.Parameters = ipxeTestParams("image_url", "http://example.com/image.qcow2", "image_url", "http://example.com/image.qcow2")
	if ipxeScriptHash(&dup) == baseHash {
		t.Error("a duplicate parameter kept the hash")
	}
}

func TestIpxeToLower(t *testing.T) {
	// Rust str::to_lowercase; the last four differ from strings.ToLower.
	cases := []struct{ in, want string }{
		{"IMAGE_URL", "image_url"},
		{"Extra", "extra"},
		{"ÀÉ", "àé"},
		{"ΌΣΟΣ", "όσος"},
		{"ΌΣΟΣ ΣΑΣ", "όσος σας"},
		{"Σ", "σ"},
		{"AΣ.", "aς."},
		{"İ", "i̇"},
	}
	for _, c := range cases {
		if got := ipxeToLower(c.in); got != c.want {
			t.Errorf("ipxeToLower(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestIpxeRender(t *testing.T) {
	kernelInitrd := func(kernel, initrd ipxeTemplateArtifact, params ...string) ipxeScript {
		kernel.Name, initrd.Name = "kernel", "initrd"
		return ipxeScript{TemplateID: ipxeTestInitrdID, Parameters: ipxeTestParams(params...),
			Artifacts: []ipxeTemplateArtifact{kernel, initrd}}
	}
	const kernelInitrdHead = "#!ipxe\nset base_url http://pxe.local\nset console ttyS0,115200\n\n"
	scout := func(id string, extra ...string) ipxeScript {
		params := ipxeTestParams("mac", "02:00:00:00:00:01", "cli_cmd", "auto-detect", "machine_id", "machine",
			"server_uri", "https://api.example:1079", "ExtraFlag", "https://images.example/pxe_uri")
		return ipxeScript{Name: "Test", TemplateID: id, Parameters: append(params, ipxeTestParams(extra...)...)}
	}
	const scoutDiscovered = "isset ${nico-discovered-pxe-url} && set scout-pxe-argument pxe_uri=${nico-discovered-pxe-url} ||\n"
	const scoutX86Kernel = "kernel ${base-url}/internal/x86_64/scout.efi mac=02:00:00:00:00:01 console=tty0 console=ttyS0 pci=realloc=off iommu=off cli_cmd=auto-detect machine_id=machine server_uri=https://api.example:1079 ds=nocloud;s=${scout-cloudinit-url} ExtraFlag=https://images.example/pxe_uri ${scout-pxe-argument} ||\nboot ||"
	whoami := ipxeDefaultRenderer().templateByID(ipxeTestWhoamiID).Template

	cases := []struct {
		scenario string
		script   ipxeScript
		reserved []ipxeTemplateParameter
		want     string
	}{
		{
			// Rust: test_render_qcow_template. {{extra}} is empty, so the
			// chain line's trailing space is trimmed, and the template's final
			// newline is dropped by lines().join.
			scenario: "qcow image",
			script:   ipxeScript{Name: "Test OS", Description: ipxeTestStr("Test operating system"), TemplateID: ipxeTestQcowID, Parameters: ipxeTestParams("image_url", "http://example.com/image.qcow2")},
			reserved: ipxeTestStdReserved(),
			want:     ipxeTestQcowHead + "http://example.com/image.qcow2\nboot",
		},
		{
			// Rust: test_render_with_extra_params. Unconsumed parameters join
			// {{extra}} in definition order.
			scenario: "extra parameters",
			script: ipxeScript{TemplateID: ipxeTestQcowID, Parameters: ipxeTestParams("image_url", "http://example.com/image.qcow2",
				"image_sha", "sha256:abc123", "rootfs_uuid", "12345678", "ds", "nocloud;s=${tenant-cloudinit-url}")},
			reserved: ipxeTestStdReserved(),
			want:     ipxeTestQcowHead + "http://example.com/image.qcow2 image_sha=sha256:abc123 rootfs_uuid=12345678 ds=nocloud;s=${tenant-cloudinit-url}\nboot",
		},
		{
			// Rust: test_case_insensitive_parameter_matching.
			scenario: "names match case-insensitively",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Parameters: ipxeTestParams("IMAGE_URL", "http://example.com/image.qcow2")},
			reserved: ipxeTestParams("BASE_URL", "http://pxe.local", "CONSOLE", "ttyS0,115200"),
			want:     ipxeTestQcowHead + "http://example.com/image.qcow2\nboot",
		},
		{
			// Rust: test_case_preserved_in_extra.
			scenario: "extra keeps the original case",
			script: ipxeScript{TemplateID: ipxeTestQcowID, Parameters: ipxeTestParams("image_url", "http://example.com/image.qcow2",
				"MyCustomParam", "value1", "AnotherParam", "value2")},
			reserved: ipxeTestStdReserved(),
			want:     ipxeTestQcowHead + "http://example.com/image.qcow2 MyCustomParam=value1 AnotherParam=value2\nboot",
		},
		{
			// Rust: test_duplicate_parameters_occurrence_based.
			scenario: "second occurrence of a required parameter goes to extra",
			script: ipxeScript{TemplateID: ipxeTestQcowID, Parameters: ipxeTestParams("image_url", "http://example.com/image.qcow2",
				"image_url", "http://example.com/duplicate.qcow2")},
			reserved: ipxeTestStdReserved(),
			want:     ipxeTestQcowHead + "http://example.com/image.qcow2 image_url=http://example.com/duplicate.qcow2\nboot",
		},
		{
			// Rust: test_double_space_cleanup, test_empty_optional_parameters_not_in_extra.
			scenario: "empty optional parameter is dropped",
			script: ipxeScript{TemplateID: ipxeTestQcowID, Parameters: ipxeTestParams("image_url", "http://example.com/image.qcow2",
				"empty1", "", "opt1", "value1")},
			reserved: ipxeTestStdReserved(),
			want:     ipxeTestQcowHead + "http://example.com/image.qcow2 opt1=value1\nboot",
		},
		{
			// Step 1 skips empty values: the empty first image_url is neither
			// consumed nor emitted, the second fills the placeholder.
			scenario: "empty required value is skipped for the next occurrence",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Parameters: ipxeTestParams("image_url", "", "Image_URL", "http://example.com/second.qcow2")},
			reserved: ipxeTestStdReserved(),
			want:     ipxeTestQcowHead + "http://example.com/second.qcow2\nboot",
		},
		{
			// Rust: test_parameter_and_artifact_same_name_in_required.
			scenario: "artifact named like a required parameter is not used",
			script: ipxeScript{TemplateID: ipxeTestQcowID, Parameters: ipxeTestParams("image_url", "param_value"),
				Artifacts: []ipxeTemplateArtifact{{Name: "image_url", URL: "artifact_url"}}},
			reserved: ipxeTestStdReserved(),
			want:     ipxeTestQcowHead + "param_value\nboot",
		},
		{
			// Spaces inside values collapse too, and trailing spaces go.
			scenario: "runs of spaces collapse everywhere",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Parameters: ipxeTestParams("image_url", "a   b", "opt", "c    d  ")},
			reserved: ipxeTestStdReserved(),
			want:     ipxeTestQcowHead + "a b opt=c d\nboot",
		},
		{
			// Rust: test_render_ubuntu_autoinstall. The template appends
			// ",115200" to the console value; base_url has no placeholder.
			scenario: "ubuntu autoinstall, remote artifacts",
			script: ipxeScript{TemplateID: ipxeTestUbuntuID, Artifacts: []ipxeTemplateArtifact{
				{Name: "install_iso", URL: ipxeTestISOURL}, {Name: "kernel", URL: ipxeTestKernelURL}, {Name: "initrd", URL: ipxeTestInitrdURL}}},
			reserved: ipxeTestStdReserved(),
			want: "#!ipxe\n# Ubuntu autoinstall template\nkernel " + ipxeTestKernelURL + " BOOTIF=01-${netX/mac:hexhyp} ip=dhcp fb=false url=" + ipxeTestISOURL +
				" autoinstall ds=nocloud-net;s=${tenant-cloudinit-url} console=tty0 console=ttyS0,115200,115200 initrd=initrd.magic\ninitrd " + ipxeTestInitrdURL + "\nboot",
		},
		{
			// Rust: test_render_with_artifacts.
			scenario: "ubuntu autoinstall, cached artifacts",
			script: ipxeScript{TemplateID: ipxeTestUbuntuID, Artifacts: []ipxeTemplateArtifact{
				{Name: "install_iso", URL: ipxeTestISOURL},
				{Name: "kernel", URL: ipxeTestKernelURL, SHA: ipxeTestStr("sha256:abc123"), CachedURL: ipxeTestStr("http://pxe.local/artifacts/kernel-abc123")},
				{Name: "initrd", URL: ipxeTestInitrdURL, SHA: ipxeTestStr("sha256:def456"), CachedURL: ipxeTestStr("http://pxe.local/artifacts/initrd-def456")}}},
			reserved: ipxeTestStdReserved(),
			want: "#!ipxe\n# Ubuntu autoinstall template\nkernel http://pxe.local/artifacts/kernel-abc123 BOOTIF=01-${netX/mac:hexhyp} ip=dhcp fb=false url=" + ipxeTestISOURL +
				" autoinstall ds=nocloud-net;s=${tenant-cloudinit-url} console=tty0 console=ttyS0,115200,115200 initrd=initrd.magic\ninitrd http://pxe.local/artifacts/initrd-def456\nboot",
		},
		{
			scenario: "CacheAsNeeded uncached and RemoteOnly cached use the remote URL",
			script: kernelInitrd(ipxeTemplateArtifact{URL: "http://remote/k"},
				ipxeTemplateArtifact{URL: "http://remote/i", CacheStrategy: ipxeRemoteOnly, CachedURL: ipxeTestStr("http://cache/i")},
				"kernel_params", "root=/dev/sda1 quiet", "debug", "1"),
			reserved: ipxeTestStdReserved(),
			want:     kernelInitrdHead + "kernel http://remote/k root=/dev/sda1 quiet debug=1\ninitrd http://remote/i\nboot",
		},
		{
			scenario: "CachedOnly cached and LocalOnly cached",
			script: kernelInitrd(ipxeTemplateArtifact{URL: "http://remote/k", CacheStrategy: ipxeCachedOnly, CachedURL: ipxeTestStr("http://cache/k")},
				ipxeTemplateArtifact{URL: "${base_url}/local/i", CacheStrategy: ipxeLocalOnly, CachedURL: ipxeTestStr("http://cache/i")},
				"kernel_params", "quiet"),
			reserved: ipxeTestStdReserved(),
			want:     kernelInitrdHead + "kernel http://cache/k quiet\ninitrd ${base_url}/local/i\nboot",
		},
		{
			// Artifact names match case-insensitively; a second artifact of
			// the same name is left unused (artifacts never reach {{extra}}).
			scenario: "artifact names match case-insensitively, surplus artifact unused",
			script: ipxeScript{TemplateID: ipxeTestInitrdID, Parameters: ipxeTestParams("KERNEL_PARAMS", "quiet"),
				Artifacts: []ipxeTemplateArtifact{{Name: "INITRD", URL: "http://remote/i"}, {Name: "Kernel", URL: "http://remote/k1"}, {Name: "kernel", URL: "http://remote/k2"}}},
			reserved: ipxeTestStdReserved(),
			want:     kernelInitrdHead + "kernel http://remote/k1 quiet\ninitrd http://remote/i\nboot",
		},
		{
			// Rust: discovery_scout_templates_render_one_pxe_argument, row 1.
			// The last non-empty pxe_uri wins; none of them reach {{extra}}.
			scenario: "scout aarch64 with several pxe_uri",
			script:   scout(ipxeTestScoutArm, "pxe_uri", "http://first.example", "pxe_uri", "http://selected.example:8080", "pxe_uri", ""),
			reserved: ipxeTestParams("base_url", "${base-url}", "console", "${base-url}"),
			want: "#!ipxe\nclear scout-pxe-argument ||\nset scout-pxe-argument pxe_uri=http://selected.example:8080 ||\n" + scoutDiscovered +
				"kernel ${base-url}/internal/aarch64/scout.efi mac=02:00:00:00:00:01 console=tty0 console=ttyS0,115200 pci=realloc=off iommu=off cli_cmd=auto-detect machine_id=machine server_uri=https://api.example:1079 ds=nocloud;s=${scout-cloudinit-url} ExtraFlag=https://images.example/pxe_uri ${scout-pxe-argument} ||\nboot ||",
		},
		{
			// Row 2.
			scenario: "scout x86_64 with one pxe_uri",
			script:   scout(ipxeTestScoutX86, "pxe_uri", "http://configured.example", "serial_console", "ttyS0"),
			reserved: ipxeTestParams("base_url", "${base-url}"),
			want:     "#!ipxe\nclear scout-pxe-argument ||\nset scout-pxe-argument pxe_uri=http://configured.example ||\n" + scoutDiscovered + scoutX86Kernel,
		},
		{
			// Row 3: no pxe_uri leaves the fallback line empty.
			scenario: "scout x86_64 without pxe_uri",
			script:   scout(ipxeTestScoutX86, "serial_console", "ttyS0"),
			reserved: ipxeTestParams("base_url", "${base-url}"),
			want:     "#!ipxe\nclear scout-pxe-argument ||\n\n" + scoutDiscovered + scoutX86Kernel,
		},
		{
			// The fallback matches the exact name `pxe_uri` only: PXE_URI is
			// an ordinary extra parameter.
			scenario: "scout x86_64 with PXE_URI in another case",
			script:   scout(ipxeTestScoutX86, "PXE_URI", "http://upper.example", "serial_console", "ttyS0"),
			reserved: ipxeTestParams("base_url", "${base-url}"),
			want: "#!ipxe\nclear scout-pxe-argument ||\n\n" + scoutDiscovered +
				"kernel ${base-url}/internal/x86_64/scout.efi mac=02:00:00:00:00:01 console=tty0 console=ttyS0 pci=realloc=off iommu=off cli_cmd=auto-detect machine_id=machine server_uri=https://api.example:1079 ds=nocloud;s=${scout-cloudinit-url} ExtraFlag=https://images.example/pxe_uri PXE_URI=http://upper.example ${scout-pxe-argument} ||\nboot ||",
		},
		{
			// Rust: test_render_whoami_static_template: the template with
			// trailing whitespace trimmed per line (and no final newline).
			scenario: "whoami static template",
			script:   ipxeScript{Name: "WhoAmI", TemplateID: ipxeTestWhoamiID},
			reserved: nil,
			want:     strings.TrimSuffix(whoami, "\n"),
		},
	}
	for _, c := range cases {
		t.Run(c.scenario, func(t *testing.T) {
			got, err := ipxeRender(ipxeTestHashed(c.script), c.reserved)
			if err != nil {
				t.Fatalf("render failed: %v", err)
			}
			if got != c.want {
				t.Fatalf("rendered:\n%s\nwant:\n%s", got, c.want)
			}
		})
	}

	// The whoami case leans on the template itself; pin the lines the Rust
	// test asserts so that is not circular.
	for _, line := range []string{
		"echo ${nvgreen}${bold}IP............${boldoff}${white} ${netX/ip}",
		"echo ${nvgreen}${bold}IPv6 Gateway..${boldoff}${white} ${netX/gateway6}",
		"echo ${nvgreen}${bold}IPv6 DNS......${boldoff}${white} ${netX/dns6}",
	} {
		if !strings.Contains("\n"+whoami, "\n"+line+"\n") {
			t.Errorf("whoami template lacks line %q", line)
		}
	}
}

func TestIpxeRenderStaticMenu(t *testing.T) {
	got, err := ipxeRender(ipxeTestHashed(ipxeScript{TemplateID: ipxeStaticMenuTemplateID}), nil)
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	// The menu has no placeholders; rendering only collapses runs of spaces
	// and trims line ends.
	if !strings.HasPrefix(got, "#!ipxe\n") || strings.Contains(got, "  ") || strings.HasSuffix(got, "\n") {
		t.Fatalf("unexpected menu rendering:\n%s", got)
	}
	gotLines, srcLines := strings.Split(got, "\n"), strings.Split(strings.TrimSuffix(ipxeStaticMenuTemplate, "\n"), "\n")
	if len(gotLines) != len(srcLines) {
		t.Fatalf("rendered %d lines, menu script has %d", len(gotLines), len(srcLines))
	}
	for i := range srcLines {
		if strings.Join(strings.Fields(gotLines[i]), " ") != strings.Join(strings.Fields(srcLines[i]), " ") {
			t.Errorf("line %d: %q, source %q", i+1, gotLines[i], srcLines[i])
		}
	}
}

// Templates supplied to the renderer, as DefaultIpxeScriptRenderer::with_templates.
func TestIpxeRenderSuppliedTemplates(t *testing.T) {
	cases := []struct {
		scenario string
		template ipxeTemplate
		params   []ipxeTemplateParameter
		reserved []ipxeTemplateParameter
		want     string
		wantErr  string
	}{
		{
			// Rust: supplied_scout_named_template_preserves_extra_arguments.
			scenario: "scout-named template without the fallback placeholder keeps pxe_uri in extra",
			template: ipxeTemplate{ID: "custom-scout", Name: "discovery-scout-x86_64", Template: "#!ipxe\nkernel https://images.example/scout.efi {{extra}}"},
			params:   ipxeTestParams("pxe_uri", "http://configured.example"),
			want:     "#!ipxe\nkernel https://images.example/scout.efi pxe_uri=http://configured.example",
		},
		{
			// The fallback applies only to the two built-in template names.
			scenario: "fallback placeholder under another name is left unreplaced",
			template: ipxeTemplate{ID: "t", Name: "other", Template: "{{scout_pxe_fallback}}\nboot {{extra}}"},
			params:   ipxeTestParams("pxe_uri", "http://configured.example"),
			wantErr:  "unreplaced placeholders found: {{scout_pxe_fallback}}",
		},
		{
			// Required names are consumed in required_params order, each
			// taking the next unconsumed non-empty match: a <- A=1, b <- b=2,
			// a <- a=3. Each value replaces the first remaining placeholder
			// of its name; a=4 is left for {{extra}}.
			scenario: "repeated required parameter is consumed in order",
			template: ipxeTemplate{ID: "t", Name: "dup", RequiredParams: []string{"a", "B", "a"}, Template: "x {{a}} {{b}} {{a}} {{extra}}\n"},
			params:   ipxeTestParams("A", "1", "b", "2", "a", "", "a", "3", "a", "4"),
			want:     "x 1 2 3 a=4",
		},
		{
			scenario: "repeated required parameter short by one",
			template: ipxeTemplate{ID: "t", Name: "dup", RequiredParams: []string{"a", "b", "A"}, Template: "x {{a}} {{b}} {{a}}\n"},
			params:   ipxeTestParams("a", "1", "b", "2", "a", ""),
			wantErr:  "required parameter missing or empty: a (need 2 occurrences, have 1)",
		},
		{
			scenario: "repeated required artifact short by one",
			template: ipxeTemplate{ID: "t", Name: "dup", RequiredArtifacts: []string{"disk", "Disk"}, Template: "x {{disk}} {{disk}}\n"},
			wantErr:  "artifact not found: disk (need 2 occurrences, have 0)",
		},
		{
			// Rust: test_unreplaced_placeholders (check_unreplaced_placeholders).
			scenario: "placeholders nothing fills are reported",
			template: ipxeTemplate{ID: "t", Name: "left", Template: "#!ipxe\nkernel {{image_url}} initrd={{initrd}}\n"},
			wantErr:  "unreplaced placeholders found: {{image_url}}, {{initrd}}",
		},
		{
			// A placeholder name in upper case is never filled: keys are lowercase.
			scenario: "upper-case placeholder is not filled",
			template: ipxeTemplate{ID: "t", Name: "upper", RequiredParams: []string{"Foo"}, Template: "x {{Foo}}\n"},
			params:   ipxeTestParams("foo", "1"),
			wantErr:  "unreplaced placeholders found: {{Foo}}",
		},
		{
			// Reserved lookup takes the first provided match; duplicates of a
			// reserved name are allowed (Rust: test_unexpected_reserved_parameter
			// passes `console` twice and fails only on the unknown name).
			scenario: "first reserved value wins",
			template: ipxeTemplate{ID: "t", Name: "res", ReservedParams: []string{"Base_URL"}, Template: "set {{base_url}}\r\nboot \t\n\n"},
			reserved: ipxeTestParams("BASE_URL", "one", "base_url", "two"),
			want:     "set one\nboot\n",
		},
	}
	for _, c := range cases {
		t.Run(c.scenario, func(t *testing.T) {
			renderer := &ipxeRenderer{templates: []ipxeTemplate{c.template}}
			script := ipxeTestHashed(ipxeScript{Name: "Test", TemplateID: c.template.ID, Parameters: c.params})
			got, err := renderer.render(script, c.reserved)
			if c.wantErr != "" {
				if err == nil || err.Error() != c.wantErr {
					t.Fatalf("got %q, error %v; want error %q", got, err, c.wantErr)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

func TestIpxeRenderErrors(t *testing.T) {
	qcowParams := ipxeTestParams("image_url", "http://example.com/image.qcow2")
	ubuntuArtifacts := []ipxeTemplateArtifact{ipxeTestArtifact("install_iso"), ipxeTestArtifact("kernel"), ipxeTestArtifact("initrd")}
	cases := []struct {
		scenario string
		script   ipxeScript
		rawHash  bool // leave script.Hash as given
		reserved []ipxeTemplateParameter
		kind     ipxeErrorKind
		wantErr  string
	}{
		{
			scenario: "unknown template",
			script:   ipxeScript{TemplateID: "00000000-0000-0000-0000-000000000000", Parameters: qcowParams},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrTemplateNotFound,
			wantErr:  "template not found: 00000000-0000-0000-0000-000000000000",
		},
		{
			// Rust: test_extra_parameter_name_reserved.
			scenario: "parameter named extra",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Parameters: append(ipxeTestParams("extra", "some_value"), qcowParams...)},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrReservedParameterFound,
			wantErr:  "reserved parameter found in OS definition: 'extra' (normalized to 'extra' which is globally reserved for {{extra}} placeholder)",
		},
		{
			// Rust: test_extra_case_insensitive_rejected.
			scenario: "parameter named Extra",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Parameters: append(qcowParams[:1:1], ipxeTestParams("Extra", "not_allowed")...)},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrReservedParameterFound,
			wantErr:  "reserved parameter found in OS definition: 'Extra' (normalized to 'extra' which is globally reserved for {{extra}} placeholder)",
		},
		{
			// Rust: test_extra_artifact_name_reserved.
			scenario: "artifact named extra",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Parameters: qcowParams, Artifacts: []ipxeTemplateArtifact{ipxeTestArtifact("EXTRA")}},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrReservedParameterFound,
			wantErr:  "reserved parameter found in OS definition: 'EXTRA' (normalized to 'extra' which is globally reserved, cannot be used as artifact name)",
		},
		{
			// Rust: validate_rejects_each_invalid_definition, base_url row.
			// The name is reported as written.
			scenario: "template-reserved parameter in the definition",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Parameters: append(qcowParams[:1:1], ipxeTestParams("Base_URL", "http://bad")...)},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrReservedParameterFound,
			wantErr:  "reserved parameter found in OS definition: Base_URL",
		},
		{
			// Rust: test_unreplaced_placeholders, first half.
			scenario: "required parameter missing",
			script:   ipxeScript{TemplateID: ipxeTestQcowID},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrRequiredParameterMissing,
			wantErr:  "required parameter missing or empty: image_url (need 1 occurrences, have 0)",
		},
		{
			scenario: "required parameter empty",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Parameters: ipxeTestParams("image_url", "")},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrRequiredParameterMissing,
			wantErr:  "required parameter missing or empty: image_url (need 1 occurrences, have 0)",
		},
		{
			// validate counts a same-named artifact towards a required
			// parameter, but render only consumes parameters for it, so the
			// placeholder survives to the final check.
			scenario: "required parameter supplied only as an artifact",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Artifacts: []ipxeTemplateArtifact{ipxeTestArtifact("image_url")}},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrUnreplacedPlaceholders,
			wantErr:  "unreplaced placeholders found: {{image_url}}",
		},
		{
			// Rust: validate_rejects_each_invalid_definition, initrd row.
			scenario: "required artifact missing",
			script:   ipxeScript{TemplateID: ipxeTestUbuntuID, Artifacts: ubuntuArtifacts[:2]},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrArtifactNotFound,
			wantErr:  "artifact not found: initrd (need 1 occurrences, have 0)",
		},
		{
			scenario: "required artifact with an empty url",
			script:   ipxeScript{TemplateID: ipxeTestUbuntuID, Artifacts: append(ubuntuArtifacts[:2:2], ipxeTemplateArtifact{Name: "initrd"})},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrArtifactNotFound,
			wantErr:  "artifact not found: initrd (need 1 occurrences, have 0)",
		},
		{
			scenario: "optional parameter but no extra placeholder",
			script:   ipxeScript{TemplateID: ipxeTestUbuntuID, Parameters: ipxeTestParams("foo", "bar"), Artifacts: ubuntuArtifacts},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrExtraParametersNotSupported,
			wantErr:  "optional parameters provided but {{extra}} not in template",
		},
		{
			// An empty optional parameter still counts as optional.
			scenario: "empty optional parameter but no extra placeholder",
			script:   ipxeScript{TemplateID: ipxeTestUbuntuID, Parameters: ipxeTestParams("foo", ""), Artifacts: ubuntuArtifacts},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrExtraParametersNotSupported,
			wantErr:  "optional parameters provided but {{extra}} not in template",
		},
		{
			// Rust: validate_rejects_each_invalid_definition, hash row.
			scenario: "hash mismatch",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Hash: "deliberately-wrong", Parameters: qcowParams},
			rawHash:  true,
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrHashMismatch,
			wantErr:  "hash mismatch: expected deliberately-wrong, got b88217a74fd866095487ff24c90d3788293df472ef903314a26c7437cd25cb09",
		},
		{
			// The hash check is the last validation step.
			scenario: "missing parameter is reported before a wrong hash",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Hash: "deliberately-wrong"},
			rawHash:  true,
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrRequiredParameterMissing,
			wantErr:  "required parameter missing or empty: image_url (need 1 occurrences, have 0)",
		},
		{
			// Rust: test_missing_reserved_parameter.
			scenario: "missing reserved parameter",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Parameters: qcowParams},
			reserved: ipxeTestParams("base_url", "http://pxe.local"),
			kind:     ipxeErrMissingReservedParameter,
			wantErr:  "missing reserved parameter: console",
		},
		{
			// Rust: test_unexpected_reserved_parameter.
			scenario: "unexpected reserved parameter",
			script:   ipxeScript{TemplateID: ipxeTestQcowID, Parameters: qcowParams},
			reserved: ipxeTestParams("base_url", "http://pxe.local", "console", "ttyS0,115200", "console", "ttyS0,115200", "extra_reserved", "value"),
			kind:     ipxeErrUnexpectedReservedParameter,
			wantErr:  "unexpected reserved parameter: extra_reserved",
		},
		{
			scenario: "reserved parameter for a template that has none",
			script:   ipxeScript{TemplateID: ipxeTestWhoamiID},
			reserved: ipxeTestParams("base_url", "http://pxe.local"),
			kind:     ipxeErrUnexpectedReservedParameter,
			wantErr:  "unexpected reserved parameter: base_url",
		},
		{
			// Validation runs before the reserved-parameter check.
			scenario: "definition errors are reported before reserved-parameter errors",
			script:   ipxeScript{TemplateID: ipxeTestQcowID},
			reserved: nil,
			kind:     ipxeErrRequiredParameterMissing,
			wantErr:  "required parameter missing or empty: image_url (need 1 occurrences, have 0)",
		},
		{
			scenario: "CachedOnly artifact without a cached url",
			script: ipxeScript{TemplateID: ipxeTestInitrdID, Parameters: ipxeTestParams("kernel_params", "quiet"), Artifacts: []ipxeTemplateArtifact{
				{Name: "Kernel", URL: "http://remote/k", CacheStrategy: ipxeCachedOnly}, ipxeTestArtifact("initrd")}},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrCachedOnlyNotCached,
			wantErr:  "artifact 'Kernel' has cache_strategy CachedOnly but no cached_url is available",
		},
		{
			scenario: "cache strategy outside the Rust enum",
			script: ipxeScript{TemplateID: ipxeTestInitrdID, Parameters: ipxeTestParams("kernel_params", "quiet"), Artifacts: []ipxeTemplateArtifact{
				{Name: "kernel", URL: "http://remote/k", CacheStrategy: 7}, ipxeTestArtifact("initrd")}},
			reserved: ipxeTestStdReserved(),
			kind:     ipxeErrInvalidInput,
			wantErr:  "artifact 'kernel' has unknown cache strategy 7",
		},
	}
	for _, c := range cases {
		t.Run(c.scenario, func(t *testing.T) {
			script := &c.script
			if !c.rawHash {
				script = ipxeTestHashed(c.script)
			}
			got, err := ipxeRender(script, c.reserved)
			if err == nil {
				t.Fatalf("rendered %q, want error %q", got, c.wantErr)
			}
			if err.Error() != c.wantErr {
				t.Fatalf("error %q, want %q", err, c.wantErr)
			}
			if kind, ok := ipxeTestKind(err); !ok || kind != c.kind {
				t.Fatalf("error kind %v (%v), want %v", kind, ok, c.kind)
			}
			if got != "" {
				t.Fatalf("error came with output %q", got)
			}
		})
	}
}

// Rust: test_unreplaced_placeholders, second half.
func TestIpxeCheckUnreplacedPlaceholders(t *testing.T) {
	cases := []struct{ in, wantErr string }{
		{"#!ipxe\nkernel {{image_url}} initrd={{initrd}}\n", "unreplaced placeholders found: {{image_url}}, {{initrd}}"},
		{"#!ipxe\nkernel http://pxe.local/vmlinuz\n", ""},
		{"a {{open only", ""},
		{"a }} then {{x}}", "unreplaced placeholders found: {{x}}"},
		{"{{a\nb}} {{", "unreplaced placeholders found: {{a\nb}}"},
	}
	for _, c := range cases {
		err := ipxeCheckUnreplacedPlaceholders(c.in)
		if (err == nil) != (c.wantErr == "") || (err != nil && err.Error() != c.wantErr) {
			t.Errorf("ipxeCheckUnreplacedPlaceholders(%q) = %v, want %q", c.in, err, c.wantErr)
		}
	}
}

// Rust: test_fabricate_cached_urls_comprehensive.
func TestIpxeFabricateCachedURLs(t *testing.T) {
	script := &ipxeScript{
		Name: "Test", Hash: "test-hash", TemplateID: ipxeTestUbuntuID,
		Parameters: ipxeTestParams("install_iso", "http://example.com/ubuntu.iso"),
		Artifacts: []ipxeTemplateArtifact{
			{Name: "kernel", URL: "http://example.com/kernel", SHA: ipxeTestStr("sha256:test123")},
			{Name: "initrd", URL: "http://example.com/initrd"},
			{Name: "remote", URL: "http://example.com/remote", SHA: ipxeTestStr("sha256:remote"), CacheStrategy: ipxeRemoteOnly},
			{Name: "local", URL: "${base-url}/local.img", SHA: ipxeTestStr("sha256:local")},
			{Name: "site", URL: "http://site/local", SHA: ipxeTestStr("sha256:site"), CacheStrategy: ipxeLocalOnly},
			{Name: "done", URL: "http://example.com/done", SHA: ipxeTestStr("sha256:done"), CachedURL: ipxeTestStr("http://already")},
			{Name: "must", URL: "http://example.com/must", CacheStrategy: ipxeCachedOnly},
		},
	}
	initrdSum := sha256.Sum256([]byte("initrdhttp://example.com/initrd"))
	mustSum := sha256.Sum256([]byte("musthttp://example.com/must"))
	want := []*string{
		ipxeTestStr("${base_url}/sha256:test123"),
		ipxeTestStr("${base_url}/" + hex.EncodeToString(initrdSum[:])),
		nil,
		ipxeTestStr("${base_url}/sha256:local"),
		nil,
		ipxeTestStr("http://already"),
		ipxeTestStr("${base_url}/" + hex.EncodeToString(mustSum[:])),
	}
	got := ipxeFabricateCachedURLs(script)
	for i, w := range want {
		g := got.Artifacts[i].CachedURL
		if (g == nil) != (w == nil) || (g != nil && *g != *w) {
			t.Errorf("artifact %s: cached url %v, want %v", got.Artifacts[i].Name, g, w)
		}
	}
	if script.Artifacts[0].CachedURL != nil || script.Artifacts[1].CachedURL != nil {
		t.Error("the input definition was modified")
	}
	if got.Hash != "test-hash" || got.TemplateID != script.TemplateID || !reflect.DeepEqual(got.Parameters, script.Parameters) {
		t.Errorf("other fields changed: %+v", got)
	}
}
