package manifest

import "testing"

const pluginYAML = `
name: zsh-autosuggestions
description: Fish-like autosuggestions for zsh
category: shell
dependencies: [zsh]
verify:
  plugin:
    entry: zsh-autosuggestions.zsh
    entry_sha256: eec7ba8f7a71414ace0ea0fab0908d005b24cf65d83b169c0ff97815d3cfc51a
install:
  linux:
    strategy: shell-plugin
    repository: zsh-users/zsh-autosuggestions
    release_tag: v0.7.1
    plugin_asset: v0.7.1.tar.gz
    plugin_sha256: 0df7affff21cd87ed298e6a3970ed08a1dd66a6efa676454ee5b091ad503badf
    entry: zsh-autosuggestions.zsh
    entry_sha256: eec7ba8f7a71414ace0ea0fab0908d005b24cf65d83b169c0ff97815d3cfc51a
`

func TestShellPluginManifestValid(t *testing.T) {
	tool, err := Parse([]byte(pluginYAML))
	if err != nil {
		t.Fatal(err)
	}
	if RequiresPrivilege(tool.Install["linux"]) {
		t.Fatal("shell-plugin must not require privilege")
	}
}

func TestShellPluginManifestRejects(t *testing.T) {
	cases := map[string]string{
		"entry traversal": replace(pluginYAML, "entry: zsh-autosuggestions.zsh\n    entry_sha256: eec7", "entry: ../evil.zsh\n    entry_sha256: eec7"),
		"asset not tag":   replace(pluginYAML, "plugin_asset: v0.7.1.tar.gz", "plugin_asset: latest.tar.gz"),
		"bad plugin sha":  replace(pluginYAML, "plugin_sha256: 0df7", "plugin_sha256: zz07"),
		"verify mismatch": replace(pluginYAML, "entry_sha256: eec7ba8f7a71414ace0ea0fab0908d005b24cf65d83b169c0ff97815d3cfc51a\ninstall:", "entry_sha256: 156ebe9530eb991dcef54d476967e2ff4338d35dabaaff9e5462673a287cc63b\ninstall:"),
		"binary field":    pluginYAML + "",
	}
	// binary field case needs an actual binary map; build it directly.
	cases["binary field"] = replace(pluginYAML, "    entry: zsh-autosuggestions.zsh\n    entry_sha256: eec7",
		"    binary: {amd64: x}\n    entry: zsh-autosuggestions.zsh\n    entry_sha256: eec7")
	for name, y := range cases {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

func replace(s, old, new string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	return s
}
