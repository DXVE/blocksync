package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ExcludesForDir 让单目录命令按目录取到所属目录对的规则，不依赖配置项是否还在。
func TestExcludesForDir(t *testing.T) {
	c := &Config{}
	c.SetExcludes(`C:\data\a`, `E:\backup\a`, []string{`*.tmp`})

	if got := c.ExcludesForDir(`c:\DATA\a\`); len(got) != 1 || got[0] != `*.tmp` {
		t.Errorf("本地侧应取到规则，实际 %q", got)
	}
	if got := c.ExcludesForDir(`E:\backup\a`); len(got) != 1 || got[0] != `*.tmp` {
		t.Errorf("载体侧应取到同一规则，实际 %q", got)
	}
	if got := c.ExcludesForDir(`D:\other`); got != nil {
		t.Errorf("未登记目录应返回 nil，实际 %q", got)
	}
	if got := (*Config)(nil).ExcludesForDir(`C:\data\a`); got != nil {
		t.Errorf("空配置应返回 nil，实际 %q", got)
	}
}

func TestExcludesForPairIsDirectionIndependent(t *testing.T) {
	c := &Config{}
	c.SetExcludes(`C:\data\a`, `E:\backup\a`, []string{`*.tmp`})

	for _, pair := range [][2]string{
		{`C:\data\a`, `E:\backup\a`},
		{`E:\backup\a`, `C:\data\a`},
		{`c:\DATA\a`, `e:\backup\a\`},
	} {
		got := c.ExcludesFor(pair[0], pair[1])
		if len(got) != 1 || got[0] != `*.tmp` {
			t.Errorf("ExcludesFor(%q, %q) = %v", pair[0], pair[1], got)
		}
	}
	if got := c.ExcludesFor(`C:\data\b`, `E:\backup\a`); got != nil {
		t.Errorf("不同目录对应返回 nil，实际 %v", got)
	}
	if got := c.ExcludesFor(`C:\data\a`, ""); got != nil {
		t.Errorf("缺一侧应返回 nil，实际 %v", got)
	}
}

func TestSetExcludesKeepsOtherPairs(t *testing.T) {
	c := &Config{}
	c.SetExcludes(`C:\a`, `E:\a`, []string{"one"})
	c.SetExcludes(`C:\b`, `E:\b`, []string{"two"})
	c.SetExcludes(`E:\a`, `C:\a`, []string{"updated"})

	if len(c.ExcludeSets) != 2 {
		t.Fatalf("目录对数量 = %d, want 2", len(c.ExcludeSets))
	}
	if got := c.ExcludesFor(`C:\a`, `E:\a`); len(got) != 1 || got[0] != "updated" {
		t.Fatalf("同目录对应覆盖而不是新增，实际 %v", got)
	}
}

func TestConfigRoundTrip(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	c := &Config{SrcDir: `C:\a`, DstDir: `E:\a`}
	c.SetExcludes(`C:\a`, `E:\a`, []string{`\Recovery\`, `*\thumbs.db`})
	if err := SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ExcludesFor(`E:\a`, `C:\a`)) != 2 {
		t.Fatalf("配置往返失败: %+v", got)
	}
}

func TestSetProfileAddsUpdatesAndRenames(t *testing.T) {
	c := &Config{ActiveProfile: "A"}
	c.SetProfile("", Profile{Name: "A", SrcDir: `C:\a`, DstDir: `E:\a`})
	if len(c.Profiles) != 1 || c.Profiles[0].SrcDir != `C:\a` {
		t.Fatalf("新增配置失败: %+v", c.Profiles)
	}

	c.SetProfile("A", Profile{Name: "B", SrcDir: `C:\b`, DstDir: `E:\b`})
	if len(c.Profiles) != 1 || c.Profiles[0].Name != "B" || c.ActiveProfile != "B" {
		t.Fatalf("改名后 profiles=%+v active=%q", c.Profiles, c.ActiveProfile)
	}

	c.SetProfile("B", Profile{Name: "B", SrcDir: `C:\c`, DstDir: `E:\c`})
	if len(c.Profiles) != 1 || c.Profiles[0].SrcDir != `C:\c` {
		t.Fatalf("同名保存应覆盖而不是新增: %+v", c.Profiles)
	}
}

func TestDeleteProfileClearsActive(t *testing.T) {
	c := &Config{}
	c.SetProfile("", Profile{Name: "A", SrcDir: `C:\a`, DstDir: `E:\a`})
	c.SetProfile("", Profile{Name: "B", SrcDir: `C:\b`, DstDir: `E:\b`})
	c.ActiveProfile = "A"

	if !c.DeleteProfile("a") {
		t.Fatal("DeleteProfile 应按名称忽略大小写命中")
	}
	if len(c.Profiles) != 1 || c.Profiles[0].Name != "B" {
		t.Fatalf("删除后 profiles=%+v", c.Profiles)
	}
	if c.ActiveProfile != "" {
		t.Fatalf("删除生效配置后 active 应清空，实际 %q", c.ActiveProfile)
	}
	if c.DeleteProfile("A") {
		t.Fatal("重复删除应返回 false")
	}
}

func TestProfilePairInUseIgnoresSelf(t *testing.T) {
	c := &Config{}
	c.SetProfile("", Profile{Name: "A", SrcDir: `C:\a`, DstDir: `E:\a`})
	c.SetProfile("", Profile{Name: "B", SrcDir: `C:\b`, DstDir: `E:\b`})

	if !c.ProfilePairInUse(`E:\a`, `C:\a`, "B") {
		t.Fatal("其它配置引用该目录对应命中")
	}
	if c.ProfilePairInUse(`E:\a`, `C:\a`, "A") {
		t.Fatal("排除自身后不应命中")
	}
	if c.ProfilePairInUse(`C:\x`, `E:\x`, "") {
		t.Fatal("未使用的目录对应返回 false")
	}
}

func TestRemoveExcludes(t *testing.T) {
	c := &Config{}
	c.SetExcludes(`C:\a`, `E:\a`, []string{"one"})
	c.SetExcludes(`C:\b`, `E:\b`, []string{"two"})

	if !c.RemoveExcludes(`E:\a`, `C:\a`) {
		t.Fatal("应按无序目录对删除")
	}
	if got := c.ExcludesFor(`C:\a`, `E:\a`); got != nil {
		t.Fatalf("删除后应查不到规则，实际 %v", got)
	}
	if len(c.ExcludeSets) != 1 || len(c.ExcludesFor(`C:\b`, `E:\b`)) != 1 {
		t.Fatalf("不应影响其它目录对: %+v", c.ExcludeSets)
	}
	if c.RemoveExcludes(`C:\a`, `E:\a`) {
		t.Fatal("重复删除应返回 false")
	}
}

func TestEnsureProfileMigratesLegacyDirs(t *testing.T) {
	c := &Config{SrcDir: `C:\a`, DstDir: `E:\a`}
	if !c.EnsureProfile() {
		t.Fatal("旧配置应生成默认配置")
	}
	if len(c.Profiles) != 1 || c.Profiles[0].Name != DefaultProfileName || c.ActiveProfile != DefaultProfileName {
		t.Fatalf("迁移结果 profiles=%+v active=%q", c.Profiles, c.ActiveProfile)
	}
	if c.Profiles[0].SrcDir != `C:\a` || c.Profiles[0].DstDir != `E:\a` {
		t.Fatalf("迁移应沿用原目录: %+v", c.Profiles[0])
	}
	if c.EnsureProfile() {
		t.Fatal("重复调用不应再改动")
	}

	empty := &Config{}
	if empty.EnsureProfile() || len(empty.Profiles) != 0 {
		t.Fatal("没有目录时不应生成配置")
	}

	c.ActiveProfile = "已被删除"
	if !c.EnsureProfile() || c.ActiveProfile != DefaultProfileName {
		t.Fatalf("失效的生效项应改指第一条，实际 %q", c.ActiveProfile)
	}
}

func TestNextProfileNameSkipsTaken(t *testing.T) {
	c := &Config{}
	if got := c.NextProfileName(); got != "配置1" {
		t.Fatalf("空配置应给出 配置1，实际 %q", got)
	}
	c.SetProfile("", Profile{Name: "配置1"})
	c.SetProfile("", Profile{Name: "配置3", SrcDir: `C:\c`, DstDir: `E:\c`})
	if got := c.NextProfileName(); got != "配置2" {
		t.Fatalf("应补空闲序号，实际 %q", got)
	}
	c.SetProfile("", Profile{Name: "配置2"})
	if got := c.NextProfileName(); got != "配置4" {
		t.Fatalf("连续占用后应取下一个，实际 %q", got)
	}
	var nilCfg *Config
	if got := nilCfg.NextProfileName(); got != "配置1" {
		t.Fatalf("nil 配置应退役到 配置1，实际 %q", got)
	}
}

// 方向参与匹配：只差大小写与尾斜杠仍命中；首尾对调必须不命中，
// 否则「方向无关匹配」会被误用于有方向的回填，导致方向静默翻转。
func TestMatchProfileByDirection(t *testing.T) {
	c := &Config{}
	c.SetProfile("", Profile{Name: "A", SrcDir: `C:\a`, DstDir: `E:\a`})
	c.SetProfile("", Profile{Name: "B", SrcDir: `C:\b`, DstDir: `F:\b`})

	if got := c.MatchProfile(`c:\a\`, `e:\a\`); got != "A" {
		t.Fatalf("大小写与尾斜杠差异应命中同一配置，实际 %q", got)
	}
	if got := c.MatchProfile(`E:\a`, `C:\a`); got != "" {
		t.Fatalf("首尾对调不应命中原配置，实际 %q", got)
	}
	if got := c.MatchProfile(`C:\b`, `F:\b`); got != "B" {
		t.Fatalf("MatchProfile 命中第二条失败，实际 %q", got)
	}
	if got := c.MatchProfile(`C:\x`, `E:\x`); got != "" {
		t.Fatalf("未匹配应返回空串，实际 %q", got)
	}
	if got := c.MatchProfile(`C:\a`, ""); got != "" {
		t.Fatalf("缺一侧应返回空串，实际 %q", got)
	}
}

func TestMigrateExcludesFollowsProfileDirs(t *testing.T) {
	c := &Config{}
	c.SetProfile("", Profile{Name: "A", SrcDir: `C:\a`, DstDir: `E:\a`})
	c.SetExcludes(`C:\a`, `E:\a`, []string{`\Cache\`})

	c.MigrateExcludes(`C:\a`, `E:\a`, `D:\a`, `F:\a`, "A")
	if got := c.ExcludesFor(`C:\a`, `E:\a`); got != nil {
		t.Fatalf("旧目录对的规则应被删除，实际 %v", got)
	}
	if got := c.ExcludesFor(`D:\a`, `F:\a`); len(got) != 1 || got[0] != `\Cache\` {
		t.Fatalf("新目录对应带上规则，实际 %v", got)
	}
}

func TestMigrateExcludesKeepsRulesSharedByOtherProfile(t *testing.T) {
	c := &Config{}
	c.SetProfile("", Profile{Name: "A", SrcDir: `C:\a`, DstDir: `E:\a`})
	c.SetProfile("", Profile{Name: "B", SrcDir: `C:\a`, DstDir: `E:\a`})
	c.SetExcludes(`C:\a`, `E:\a`, []string{`\Cache\`})

	c.MigrateExcludes(`C:\a`, `E:\a`, `D:\a`, `F:\a`, "A")
	if got := c.ExcludesFor(`C:\a`, `E:\a`); len(got) != 1 {
		t.Fatalf("仍被 B 使用时应保留旧规则，实际 %v", got)
	}
	if got := c.ExcludesFor(`D:\a`, `F:\a`); got != nil {
		t.Fatalf("不应复制出第二份规则，实际 %v", got)
	}
}

func TestMigrateExcludesSkipsUnchangedPair(t *testing.T) {
	c := &Config{}
	c.SetProfile("", Profile{Name: "A", SrcDir: `C:\a`, DstDir: `E:\a`})
	c.SetExcludes(`C:\a`, `E:\a`, []string{`\Cache\`})

	c.MigrateExcludes(`C:\a`, `E:\a`, `E:\a`, `C:\a`, "A")
	if len(c.ExcludeSets) != 1 || len(c.ExcludesFor(`C:\a`, `E:\a`)) != 1 {
		t.Fatalf("同一目录对不应产生改动: %+v", c.ExcludeSets)
	}
}

func TestConfigRoundTripKeepsProfiles(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	c := &Config{}
	c.SetProfile("", Profile{Name: "工作", SrcDir: `C:\w`, DstDir: `E:\w`})
	c.SetProfile("", Profile{Name: "备份", SrcDir: `C:\b`, DstDir: `F:\b`})
	c.ActiveProfile = "备份"
	c.SetExcludes(`C:\b`, `F:\b`, []string{`\Cache\`})

	if err := SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Profiles) != 2 || got.ActiveProfile != "备份" {
		t.Fatalf("配置往返后 profiles=%+v active=%q", got.Profiles, got.ActiveProfile)
	}
	if len(got.ExcludesFor(`F:\b`, `C:\b`)) != 1 {
		t.Fatalf("排除规则应随配置一起保存: %+v", got.ExcludeSets)
	}
}

// 旧版 localDir/carrierDir 结构读取时迁移到 srcDir/dstDir，重写后旧键消失。
func TestLoadConfigMigratesLegacyDirs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALAPPDATA", dir)
	p := filepath.Join(dir, "blocksync", "config.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := `{
  "localDir": "C:\\a",
  "carrierDir": "E:\\a",
  "profiles": [
    {"name": "默认", "localDir": "C:\\a", "carrierDir": "E:\\a"}
  ],
  "activeProfile": "默认"
}`
	if err := os.WriteFile(p, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got.SrcDir != `C:\a` || got.DstDir != `E:\a` {
		t.Fatalf("生效方向应迁移，实际 src=%q dst=%q", got.SrcDir, got.DstDir)
	}
	if ps, pd := got.Profiles[0].SrcDir, got.Profiles[0].DstDir; ps != `C:\a` || pd != `E:\a` {
		t.Fatalf("配置方向应迁移，实际 src=%q dst=%q", ps, pd)
	}
	if err := SaveConfig(got); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"localDir"`) || strings.Contains(string(b), `"carrierDir"`) {
		t.Fatalf("保存后不应再出现旧键:\n%s", b)
	}
	if !strings.Contains(string(b), `"srcDir"`) || !strings.Contains(string(b), `"dstDir"`) {
		t.Fatalf("保存后应以新键记录方向:\n%s", b)
	}
}

// 方向判定：只比 src/dst 有序对应，交换即不同；缺一侧一律 false。
func TestSameDirection(t *testing.T) {
	cases := []struct {
		s1, d1, s2, d2 string
		want           bool
	}{
		{`C:\a`, `E:\a`, `c:\a\`, `e:\a\`, true},
		{`C:\a`, `E:\a`, `E:\a`, `C:\a`, false},
		{`C:\a`, `E:\a`, `C:\a`, `F:\a`, false},
		{`C:\a`, ``, `C:\a`, `E:\a`, false},
	}
	for _, c := range cases {
		if got := SameDirection(c.s1, c.d1, c.s2, c.d2); got != c.want {
			t.Fatalf("SameDirection(%q,%q,%q,%q)=%v，期望 %v", c.s1, c.d1, c.s2, c.d2, got, c.want)
		}
	}
}

// 应用配置会把生效方向切到该配置；顺序变了就是方向变了，必须能被检出。
func TestAppliedProfileChangesDirection(t *testing.T) {
	c := &Config{SrcDir: `C:\a`, DstDir: `E:\a`}
	c.SetProfile("", Profile{Name: "反向", SrcDir: `E:\a`, DstDir: `C:\a`})
	var p *Profile
	_, p = c.FindProfile("反向")
	if p == nil {
		t.Fatal("配置应存在")
	}
	if SameDirection(c.SrcDir, c.DstDir, p.SrcDir, p.DstDir) {
		t.Fatal("方向不同的配置不应被判为同向")
	}
	c.SrcDir, c.DstDir = p.SrcDir, p.DstDir
	if !SameDirection(c.SrcDir, c.DstDir, `E:\a`, `C:\a`) {
		t.Fatalf("应用后生效方向应为 E→C，实际 %s→%s", c.SrcDir, c.DstDir)
	}
}
