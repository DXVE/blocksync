// 本机配置（生效目录、按目录对排除规则、具名配置）的读写，存放于用户本地配置目录，不随项目目录复制。
package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Config 本机运行所需的路径、按目录对保存的排除规则与具名配置。
// SrcDir/DstDir 是当前生效的同步方向，有序：SrcDir 为输入、DstDir 为输出。
type Config struct {
	SrcDir        string       `json:"srcDir"`
	DstDir        string       `json:"dstDir"`
	ExcludeSets   []ExcludeSet `json:"excludeSets,omitempty"`
	Profiles      []Profile    `json:"profiles,omitempty"`
	ActiveProfile string       `json:"activeProfile,omitempty"`

	// 旧版按 localDir/carrierDir 存放方向，只用于读取时迁移，保存后不再写出。
	LegacyLocalDir   string `json:"localDir,omitempty"`
	LegacyCarrierDir string `json:"carrierDir,omitempty"`
}

// ExcludeSet 一组目录对的排除规则；方向无关，A/B 交换后仍是同一组。
type ExcludeSet struct {
	A        string   `json:"a"`
	B        string   `json:"b"`
	Excludes []string `json:"excludes"`
}

// Profile 一组具名的输入/输出目录，方向有序：SrcDir 为输入、DstDir 为输出。
// 排除规则不重复存放，按目录对取自 ExcludeSets。
type Profile struct {
	Name   string `json:"name"`
	SrcDir string `json:"srcDir"`
	DstDir string `json:"dstDir"`

	// 旧版字段，只用于读取时迁移。
	LegacyLocalDir   string `json:"localDir,omitempty"`
	LegacyCarrierDir string `json:"carrierDir,omitempty"`
}

// dirs 返回配置的有效方向，旧字段存在时以它为准（尚未迁移的配置）。
func (p Profile) dirs() (string, string) {
	if p.SrcDir == "" && p.DstDir == "" {
		return p.LegacyLocalDir, p.LegacyCarrierDir
	}
	return p.SrcDir, p.DstDir
}

// DefaultProfileName 无配置的旧版配置迁移时生成的配置名称。
const DefaultProfileName = "默认"

// FindProfile 按名称查找配置，返回下标与可写指针；不存在时返回 -1 与 nil。
func (c *Config) FindProfile(name string) (int, *Profile) {
	if c == nil {
		return -1, nil
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return -1, nil
	}
	for i := range c.Profiles {
		if strings.EqualFold(strings.TrimSpace(c.Profiles[i].Name), name) {
			return i, &c.Profiles[i]
		}
	}
	return -1, nil
}

// MatchProfile 返回与给定方向一致的配置名称；没有匹配时返回空串。
// 方向参与匹配：Src→Dst 只在配置方向相同时命中，反方向不命中，
// 避免「方向无关匹配」被用来做有方向的回填。
func (c *Config) MatchProfile(src, dst string) string {
	if c == nil || src == "" || dst == "" {
		return ""
	}
	for _, p := range c.Profiles {
		ps, pd := p.dirs()
		if SameDirection(ps, pd, src, dst) {
			return p.Name
		}
	}
	return ""
}

// NextProfileName 返回未占用的“配置N”名称，N 取当前最小的空闲序号。
func (c *Config) NextProfileName() string {
	for n := 1; ; n++ {
		name := fmt.Sprintf("配置%d", n)
		if i, _ := c.FindProfile(name); i < 0 {
			return name
		}
	}
}

// SetProfile 新增或替换配置；renameFrom 非空时先按该名称定位，用于改名。
// 生效配置跟随改名，规则由调用方负责去重校验。
func (c *Config) SetProfile(renameFrom string, p Profile) {
	p.Name = strings.TrimSpace(p.Name)
	i := -1
	if strings.TrimSpace(renameFrom) != "" {
		i, _ = c.FindProfile(renameFrom)
	}
	if i < 0 {
		i, _ = c.FindProfile(p.Name)
	}
	if i >= 0 {
		c.Profiles[i] = p
	} else {
		c.Profiles = append(c.Profiles, p)
	}
	if strings.TrimSpace(renameFrom) != "" && strings.EqualFold(c.ActiveProfile, strings.TrimSpace(renameFrom)) {
		c.ActiveProfile = p.Name
	}
}

// DeleteProfile 删除名称匹配的配置；被删的是生效配置时清空生效项，目录字段不动。
func (c *Config) DeleteProfile(name string) bool {
	i, _ := c.FindProfile(name)
	if i < 0 {
		return false
	}
	c.Profiles = append(c.Profiles[:i], c.Profiles[i+1:]...)
	if strings.EqualFold(c.ActiveProfile, strings.TrimSpace(name)) {
		c.ActiveProfile = ""
	}
	return true
}

// ProfilePairInUse 判断目录对（无序）是否仍被除 exceptName 之外的配置引用。
func (c *Config) ProfilePairInUse(a, b, exceptName string) bool {
	if c == nil {
		return false
	}
	for _, p := range c.Profiles {
		if strings.EqualFold(strings.TrimSpace(p.Name), strings.TrimSpace(exceptName)) {
			continue
		}
		ps, pd := p.dirs()
		if SamePair(ps, pd, a, b) {
			return true
		}
	}
	return false
}

// RemoveExcludes 删除目录对的排除规则，返回是否存在并已删除。
func (c *Config) RemoveExcludes(a, b string) bool {
	if c == nil || a == "" || b == "" {
		return false
	}
	ka, kb := pairKeys(a, b)
	for i := range c.ExcludeSets {
		sa, sb := pairKeys(c.ExcludeSets[i].A, c.ExcludeSets[i].B)
		if sa == ka && sb == kb {
			c.ExcludeSets = append(c.ExcludeSets[:i], c.ExcludeSets[i+1:]...)
			return true
		}
	}
	return false
}

// MigrateExcludes 把排除规则从一对目录迁移到另一对目录；
// 目录对未变、旧目录对没有规则、或旧目录对仍被其它配置引用时不做处理。
func (c *Config) MigrateExcludes(oldA, oldB, newA, newB, exceptName string) {
	if c == nil || oldA == "" || oldB == "" || SamePair(oldA, oldB, newA, newB) {
		return
	}
	if c.ProfilePairInUse(oldA, oldB, exceptName) {
		return
	}
	ex := c.ExcludesFor(oldA, oldB)
	if ex == nil {
		return
	}
	c.SetExcludes(newA, newB, ex)
	c.RemoveExcludes(oldA, oldB)
}

// EnsureProfile 在无配置时用当前目录对生成默认配置，并修正生效配置名称；返回是否改动。
// 已有配置但生效项为空或失效时改指第一条。
func (c *Config) EnsureProfile() bool {
	if c == nil {
		return false
	}
	if len(c.Profiles) == 0 {
		if c.SrcDir == "" && c.DstDir == "" {
			return false
		}
		c.Profiles = append(c.Profiles, Profile{Name: DefaultProfileName, SrcDir: c.SrcDir, DstDir: c.DstDir})
		c.ActiveProfile = DefaultProfileName
		return true
	}
	i, _ := c.FindProfile(c.ActiveProfile)
	if i < 0 {
		c.ActiveProfile = c.Profiles[0].Name
		return true
	}
	if c.ActiveProfile != c.Profiles[i].Name {
		c.ActiveProfile = c.Profiles[i].Name
		return true
	}
	return false
}

// ExcludesForDir 返回目录所属目录对的排除规则，供单目录命令取到与 sync 相同的规则。
// 规则表以目录对为键，不依赖配置项是否仍在；目录不在任何目录对中时返回 nil。
func (c *Config) ExcludesForDir(dir string) []string {
	if c == nil || strings.TrimSpace(dir) == "" {
		return nil
	}
	for i := range c.ExcludeSets {
		if SameDir(c.ExcludeSets[i].A, dir) || SameDir(c.ExcludeSets[i].B, dir) {
			return c.ExcludeSets[i].Excludes
		}
	}
	return nil
}

// SameDir 判断两个目录是否指向同一位置（忽略大小写、尾斜杠与相对写法）。
func SameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return normalizeDir(a) == normalizeDir(b)
}

// SamePair 判断两个目录对是否无序相同。
func SamePair(a1, b1, a2, b2 string) bool {
	if a1 == "" || b1 == "" || a2 == "" || b2 == "" {
		return false
	}
	x1, y1 := pairKeys(a1, b1)
	x2, y2 := pairKeys(a2, b2)
	return x1 == x2 && y1 == y2
}

// SameDirection 判断两个方向是否完全相同：输入对输入、输出对输出。
// 与 SamePair 的区别是不接受交换，用于需要区分方向的场合。
func SameDirection(src1, dst1, src2, dst2 string) bool {
	if src1 == "" || dst1 == "" || src2 == "" || dst2 == "" {
		return false
	}
	return normalizeDir(src1) == normalizeDir(src2) && normalizeDir(dst1) == normalizeDir(dst2)
}

// ExcludesFor 返回目录对的排除规则；未登记或任一侧为空时返回 nil。
func (c *Config) ExcludesFor(a, b string) []string {
	if c == nil || a == "" || b == "" {
		return nil
	}
	ka, kb := pairKeys(a, b)
	for i := range c.ExcludeSets {
		sa, sb := pairKeys(c.ExcludeSets[i].A, c.ExcludeSets[i].B)
		if sa == ka && sb == kb {
			return c.ExcludeSets[i].Excludes
		}
	}
	return nil
}

// SetExcludes 登记目录对的排除规则，保留其它目录对。
func (c *Config) SetExcludes(a, b string, excludes []string) {
	if excludes == nil {
		excludes = []string{}
	}
	ka, kb := pairKeys(a, b)
	for i := range c.ExcludeSets {
		sa, sb := pairKeys(c.ExcludeSets[i].A, c.ExcludeSets[i].B)
		if sa == ka && sb == kb {
			c.ExcludeSets[i].Excludes = excludes
			return
		}
	}
	c.ExcludeSets = append(c.ExcludeSets, ExcludeSet{A: a, B: b, Excludes: excludes})
}

// pairKeys 规范化两个目录名并排序，使 (a,b) 与 (b,a) 得到同一组键。
func pairKeys(a, b string) (string, string) {
	x, y := normalizeDir(a), normalizeDir(b)
	if x > y {
		x, y = y, x
	}
	return x, y
}

func normalizeDir(p string) string {
	p = strings.TrimSpace(p)
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// baseDir 返回本机存放配置与日志的根目录。
func baseDir() (string, error) {
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		return filepath.Join(base, "blocksync"), nil
	}
	d, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("无法确定本机配置目录: %w", err)
	}
	return filepath.Join(d, "blocksync"), nil
}

// ConfigPath 返回本机配置文件路径。
func ConfigPath() (string, error) {
	base, err := baseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "config.json"), nil
}

// LogsDir 返回本机日志目录，界面按启动时间在此建立日志文件。
func LogsDir() (string, error) {
	base, err := baseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "logs"), nil
}

// LoadConfig 读取本机配置，不存在时返回 (nil, nil)。
func LoadConfig() (*Config, error) {
	p, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c := &Config{}
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("配置文件解析失败 %s: %w", p, err)
	}
	c.migrateLegacyDirs()
	return c, nil
}

// migrateLegacyDirs 把旧版 localDir/carrierDir 迁到 srcDir/dstDir 后清空旧字段。
// 保存时会重新写盘，旧键随之消失；每次读取都幂等。
func (c *Config) migrateLegacyDirs() {
	if c.SrcDir == "" && c.DstDir == "" {
		c.SrcDir, c.DstDir = c.LegacyLocalDir, c.LegacyCarrierDir
	}
	c.LegacyLocalDir, c.LegacyCarrierDir = "", ""
	for i := range c.Profiles {
		ps, pd := c.Profiles[i].dirs()
		c.Profiles[i].SrcDir, c.Profiles[i].DstDir = ps, pd
		c.Profiles[i].LegacyLocalDir, c.Profiles[i].LegacyCarrierDir = "", ""
	}
}

// SaveConfig 原子写盘；写入前先清空旧版方向字段，保证文件里只有一套方向。
func SaveConfig(c *Config) error {
	c.LegacyLocalDir, c.LegacyCarrierDir = "", ""
	for i := range c.Profiles {
		c.Profiles[i].LegacyLocalDir, c.Profiles[i].LegacyCarrierDir = "", ""
	}
	p, err := ConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
