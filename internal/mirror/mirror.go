// 目录到目录的增量镜像：两侧各存一份块索引，只在必要时读源文件，只写变化的区间。
package mirror

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"blocksync/internal/index"
	"blocksync/internal/scan"
	"blocksync/internal/state"
)

const copyChunk = 4 << 20

// ConfirmMarker 命令行在等待确认时打印的标记行；界面据此判断需要弹确认框。
// 两侧共用同一常量，避免一处改字导致确认流程失效。
const ConfirmMarker = "需要确认后才会开始写入"

// DoneMarker 是逐文件完成行的状态词：进度行在处理前打印，完成行在处理结束后打印。
// 界面据此区分“正在处理”与“已处理完”，不把它算进进度。
const DoneMarker = "完成"

// CalcMarker 是整文件读取行的状态词：读取开始前打印，界面据此切换状态栏阶段。
const CalcMarker = "哈希计算"

// CopyMarker 是新增文件的读取行状态词：该文件没有被比对对象，这一遍读就是复制本身，
// 哈希在复制途中顺带算出，因此不称「哈希计算」，界面据此提示正在复制。
const CopyMarker = "复制"

// VerifyMarker 是写后复读校验行的状态词：写入结束后立刻重读整个目标文件，
// 大文件这段可能持续数分钟且中间没有其他输出，界面据此提示正在校验。
const VerifyMarker = "校验"

// ResultPattern 匹配 sync 结束时的汇总行，供界面提取改动数量与读写量。
var ResultPattern = regexp.MustCompile(`完成(（测试比对）)?：扫描 (\d+) 个，改动 (\d+) 个，删除 (\d+) 个；读取 (\d+(?:\.\d+)? (?:B|KiB|MiB|GiB|TiB))，(?:预计需)?写入 (\d+(?:\.\d+)? (?:B|KiB|MiB|GiB|TiB))`)

// ProgressPattern 匹配逐文件行 `[序号/总数] 状态  相对路径`；完成行同样匹配。
var ProgressPattern = regexp.MustCompile(`\[(\d+)/(\d+)\]\s*(.*)`)

// Options 一次同步的参数。
type Options struct {
	Source   string
	Target   string
	LB, SB   int64
	Workers  int
	Full     bool
	DryRun   bool
	Verify   bool
	Excludes []string
	Out      io.Writer

	// AllowMassDelete 允许一次删除超过安全上限的数量的文件。
	AllowMassDelete bool
	// AllowEmptySource 允许在输入目录没有任何数据文件时继续，从而清空输出目录。
	// 默认拒绝：路径写错、盘未插好、目录被清空时，镜像会把输出侧全部删掉。
	AllowEmptySource bool
	// NoTrash 关闭删除前的回收站：默认把待删除文件改名为
	// 输出目录下 .blocksync/trash/<本轮时间>/<相对路径>，而不是直接抹掉。
	// 改名在同一卷上是元数据操作，代价与删除相当，但保留了反悔余地。
	NoTrash bool
	// Confirm 首次同步或需要删除时征求用户同意；为 nil 表示不询问。
	Confirm func(Plan) (bool, error)

	// ExpectSrc/ExpectDst 是界面声明的期望方向；非空时要求与本次参数逐字有序一致。
	// 界面显示的与实际执行的由同一处裁决，界面上写错方向也执行不了。
	ExpectSrc, ExpectDst string
	// Protected 是本次已被只读占用的目录，仅用于把系统报错翻译成可读提示。
	Protected []string

	// protected 是 Protected 规范化后的结果，由 Run 开头填充。
	protected []string
}

// Plan 写入前对本次同步的估算，只依据文件列表，不读取文件内容。
type Plan struct {
	Source, Target string
	NewFiles       int
	NewBytes       int64
	ResizedFiles   int
	ResizedBytes   int64
	CompareFiles   int
	DeleteFiles    int
	DeleteBytes    int64
	FirstRun       bool

	// 各类文件名的前若干个，供摘要列出；只存名字，计数以对应字段为准。
	NewNames, ChangedNames, DeleteNames []string
}

// summaryNames 摘要每类最多列出的文件名个数，超出以 … 收尾。
const summaryNames = 20

// addName 收集摘要里要列出的文件名，达到上限后不再追加。
func addName(dst *[]string, rel string) {
	if len(*dst) < summaryNames {
		*dst = append(*dst, rel)
	}
}

// ErrCancelled 用户在确认阶段取消，未写入任何文件。
var ErrCancelled = errors.New("已取消：未写入任何文件")

// NeedsConfirm 首次同步或含删除时才需要确认。两者都不涉及比较：
// 前者看目标侧有没有索引目录，后者是删除计数。
func (p Plan) NeedsConfirm() bool {
	return p.FirstRun || p.DeleteFiles > 0
}

// Summary 生成给人看的计划摘要：方向与新增/变更/删除三行。
// 文件名只列前若干项，完整清单与各类体积见日志文件里的 Details。
func (p Plan) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "准备从 %s 同步到 %s", p.Source, p.Target)
	if p.FirstRun {
		b.WriteString("（首次同步）")
	}
	b.WriteString("\n")
	line := func(kind string, n int, names []string) {
		if n == 0 {
			return
		}
		s := fmt.Sprintf("%s %d 个文件", kind, n)
		if len(names) > 0 {
			s += "：" + strings.Join(names, "、")
			if n > len(names) {
				s += " …"
			}
		}
		b.WriteString(s + "\n")
	}
	// 需比对的文件本轮未必真的写入，故「变更」是预计值
	line("预计新增", p.NewFiles, p.NewNames)
	line("预计变更", p.ResizedFiles+p.CompareFiles, p.ChangedNames)
	line("预计删除", p.DeleteFiles, p.DeleteNames)
	return b.String()
}

// Details 生成只写日志文件的计划明细：各类计数与体积。
// 逐文件路径已在同一次运行的进度行里，这里不重复列出。
func (p Plan) Details() string {
	var b strings.Builder
	fmt.Fprintf(&b, "计划：首次同步=%t\n", p.FirstRun)
	fmt.Fprintf(&b, "  计数：新增=%d 大小变化=%d 需比对=%d 删除=%d\n",
		p.NewFiles, p.ResizedFiles, p.CompareFiles, p.DeleteFiles)
	fmt.Fprintf(&b, "  体积：新增=%s 大小变化=%s 删除=%s\n",
		scan.FormatSize(uint64(p.NewBytes)), scan.FormatSize(uint64(p.ResizedBytes)),
		scan.FormatSize(uint64(p.DeleteBytes)))
	return b.String()
}

// Report 同步结果统计。
type Report struct {
	FilesScanned int
	FilesChanged int
	FilesDeleted int
	BytesRead    uint64
	BytesWritten uint64
	// Skipped 输入目录中按排除规则跳过的条目（目录以 / 结尾）。
	Skipped []string
}

// Run 把 Source 目录镜像到 Target 目录。
func Run(o Options) (*Report, error) {
	if o.ExpectSrc != "" || o.ExpectDst != "" {
		if o.ExpectSrc == "" || o.ExpectDst == "" {
			return nil, errors.New("方向校验参数不完整：期望的输入目录与输出目录必须成对提供")
		}
		if !state.SameDirection(o.Source, o.Target, o.ExpectSrc, o.ExpectDst) {
			return nil, fmt.Errorf("本次方向与配置方向不一致，已停止：\n  本次参数：%s → %s\n  配置方向：%s → %s\n要启用这个方向，请先把它保存为配置",
				o.Source, o.Target, o.ExpectSrc, o.ExpectDst)
		}
	}
	if !scan.ValidateBlocks(o.LB, o.SB) {
		return nil, fmt.Errorf("块大小非法：粗块 %d 必须大于细块 %d 且能被其整除", o.LB, o.SB)
	}
	for _, p := range []string{o.Source, o.Target} {
		st, err := os.Stat(p)
		if err != nil || !st.IsDir() {
			return nil, fmt.Errorf("目录不存在: %s", p)
		}
	}
	absSrc, _ := filepath.Abs(o.Source)
	absDst, _ := filepath.Abs(o.Target)
	if absSrc == absDst {
		return nil, errors.New("输入目录与输出目录相同")
	}
	if err := CheckRoots(o.Source, o.Target); err != nil {
		return nil, err
	}
	out := o.Out
	if out == nil {
		out = io.Discard
	}
	srcRoot, err := canonicalPath(o.Source)
	if err != nil {
		return nil, err
	}
	dstRoot, err := canonicalPath(o.Target)
	if err != nil {
		return nil, err
	}
	for _, p := range o.Protected {
		if r, err := canonicalPath(p); err == nil {
			o.protected = append(o.protected, r)
		}
	}

	srcStore := index.NewStore(state.Dir(o.Source))
	dstStore := index.NewStore(state.Dir(o.Target))

	srcFiles, skipped, err := scan.WalkStats(o.Source, o.Excludes)
	if err != nil {
		return nil, fmt.Errorf("扫描输入目录失败: %w", err)
	}
	dstFiles, err := scan.Walk(o.Target, o.Excludes)
	if err != nil {
		return nil, fmt.Errorf("扫描输出目录失败: %w", err)
	}

	// 输入侧没有任何数据文件时，镜像语义会删光输出侧。源路径写错、盘未插好、
	// 目录被误清空都长这样，而这时删除恰恰是最不该发生的动作，因此默认拒绝。
	if !o.DryRun && len(srcFiles) == 0 && len(dstFiles) > 0 && !o.AllowEmptySource {
		return nil, fmt.Errorf("输入目录没有任何数据文件（%s），继续会清空输出目录里的 %d 个文件，已停止。确认输入目录无误后，加 --allow-empty-source 重新执行", o.Source, len(dstFiles))
	}

	rep := &Report{Skipped: skipped}
	inSrc := make(map[string]bool, len(srcFiles))
	dstMap := make(map[string]scan.Entry, len(dstFiles))
	for _, f := range srcFiles {
		inSrc[scan.PathKey(f.Rel)] = true
	}
	for _, f := range dstFiles {
		dstMap[scan.PathKey(f.Rel)] = f
	}
	// 输入侧被跳过的条目（排除规则命中、符号链接、联接点、非普通文件）不代表
	// 输出侧对应内容也是多余的：那些条目在源侧没有可比对象，删掉就再也回不来。
	// 因此它们整棵子树都排除在删除清单之外。
	keptBySkip := skippedPrefixes(skipped)
	var dels []scan.Entry
	for _, f := range dstFiles {
		key := scan.PathKey(f.Rel)
		if inSrc[key] || hiddenFromSource(key, keptBySkip) {
			continue
		}
		dels = append(dels, f)
	}
	w := scan.Workers(o.Workers)

	plan := buildPlan(o, srcFiles, dstMap, dels, dstStore)
	if !o.DryRun {
		if err := o.checkMassDelete(len(dels), len(srcFiles)); err != nil {
			return nil, err
		}
		if o.Confirm != nil && plan.NeedsConfirm() {
			ok, err := o.Confirm(plan)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, ErrCancelled
			}
		}
	}

	total := len(srcFiles) + len(dels)
	// 进度行在处理前打印，写入与校验期间没有输出；完成行在处理结束后补上，
	// 让“正在处理”和“已处理完”有明确边界，也便于判断卡在哪个文件。
	// dry-run 没有写入动作，结果行就是最终状态，不再补完成行。
	markDone := func(idx int, rel string) {
		if o.DryRun {
			return
		}
		fmt.Fprintf(out, "[%d/%d] %s  %s\n", idx, total, DoneMarker, rel)
	}
	// 首个文件可能长时间无输出，先报一行，避免被误认为卡死
	if o.DryRun {
		fmt.Fprintln(out, "测试比对开始…")
	} else {
		fmt.Fprintln(out, "同步任务开始…")
	}
	for i, f := range srcFiles {
		rep.FilesScanned++
		absSrcFile := filepath.Join(o.Source, filepath.FromSlash(f.Rel))
		absDstFile := filepath.Join(o.Target, filepath.FromSlash(f.Rel))

		srcIdx, err := srcStore.Load(f.Rel)
		if err != nil {
			fmt.Fprintf(out, "  提示：%s 的索引损坏，将自动重扫（不影响同步）\n", f.Rel)
			srcIdx = nil
		}
		dstIdx, err := dstStore.Load(f.Rel)
		if err != nil {
			dstIdx = nil
		}
		dstEntry, dstExists := dstMap[scan.PathKey(f.Rel)]

		srcFresh := !o.Full && srcIdx != nil &&
			srcIdx.Size == uint64(f.Size) && srcIdx.MtimeNano == f.MtimeNano &&
			srcIdx.LB == uint32(o.LB) && srcIdx.SB == uint32(o.SB)

		// 目标已有该文件却仍要重算时，标出原因，便于判断索引为何没被复用
		srcWhy := ""
		if !srcFresh && dstExists {
			switch {
			case o.Full:
				srcWhy = "全量比对"
			case srcIdx == nil:
				srcWhy = "源索引不存在"
			case srcIdx.Size != uint64(f.Size):
				srcWhy = "源文件长度变化"
			case srcIdx.MtimeNano != f.MtimeNano:
				srcWhy = "源文件修改时间变化"
			case srcIdx.LB != uint32(o.LB) || srcIdx.SB != uint32(o.SB):
				srcWhy = "块大小不同"
			default:
				srcWhy = "源索引不可用"
			}
		}

		// 目标侧索引必须与目标文件现状一致，否则重扫，避免按过期哈希算区间；
		// --full 时目标索引一并按失效处理，目标重读一遍再比对。
		dstFresh := !o.Full && dstExists && dstIdx != nil &&
			dstIdx.Size == uint64(dstEntry.Size) &&
			dstIdx.MtimeNano == dstEntry.MtimeNano &&
			dstIdx.LB == uint32(o.LB) && dstIdx.SB == uint32(o.SB)

		// 任何整文件读取开始前先出一行：大文件要读几分钟，否则界面只有开始提示。
		// 目标缺失时本轮必然整份写入：源索引可用则按全量区间复制，不可用则边读边复制，
		// 两者都是读一遍源、写一遍目标，状态词统一用「复制」。
		fullCopy := !o.DryRun && !dstExists
		readSize := int64(0)
		if !srcFresh || fullCopy {
			readSize = f.Size
		}
		if dstExists && !dstFresh && dstEntry.Size > readSize {
			readSize = dstEntry.Size
		}
		if readSize > 0 {
			marker := CalcMarker
			if fullCopy {
				marker = CopyMarker
			}
			fmt.Fprintf(out, "[%d/%d] %s  %s  %s\n", i+1, total, marker, f.Rel, scan.FormatSize(uint64(readSize)))
		}

		if dstExists {
			if !dstFresh {
				dres, err := scan.ScanFull(absDstFile, o.LB, o.SB, w)
				if err != nil {
					return nil, fmt.Errorf("读取目标文件 %s 失败: %w", f.Rel, err)
				}
				dstIdx = dres.New
				rep.BytesRead += dres.ScannedBytes
			}
		} else {
			dstIdx = nil
		}

		copied := false
		var (
			ranges    []scan.Range
			newIdx    *index.File
			writeBase *index.File
		)
		if !o.DryRun && !dstExists && !srcFresh {
			// 新文件且源索引不可信：一遍读取完成哈希与复制，避免再读一次源文件。
			if err := o.guardWriteTarget(absDstFile, srcRoot, dstRoot); err != nil {
				return nil, err
			}
			if err := ensureDistinct(absSrcFile, absDstFile); err != nil {
				return nil, err
			}
			nf, err := scan.CopyFull(absSrcFile, absDstFile, o.LB, o.SB)
			if err != nil {
				return nil, fmt.Errorf("写入 %s 失败%s: %w", f.Rel, o.protectHint(absDstFile), err)
			}
			newIdx = nf
			copied = true
			rep.BytesRead += nf.Size
		} else if srcFresh {
			// 源索引可信：新索引直接沿用，区间只靠哈希推算，不读文件内容。
			// 长度不同也要逐块比对，不能整文件重写。
			newIdx = srcIdx
			ranges = scan.RangesAgainst(srcIdx, dstIdx)
			writeBase = dstIdx
		} else {
			res, err := scan.ScanDiff(absSrcFile, o.LB, o.SB, dstIdx, w)
			if err != nil {
				return nil, fmt.Errorf("比对 %s 失败: %w", f.Rel, err)
			}
			ranges = res.Ranges
			newIdx = res.New
			writeBase = dstIdx
			rep.BytesRead += res.ScannedBytes
		}

		changedBytes := uint64(0)
		if copied {
			changedBytes = newIdx.Size
		} else {
			for _, r := range ranges {
				changedBytes += r.Len
			}
		}
		// 目标缺失或长度不同时，即使没有变化块也要写一次：覆盖空文件与截断到 0 的情况
		needWrite := changedBytes > 0 || !dstExists || (dstIdx != nil && dstIdx.Size != uint64(f.Size))

		// 结果只有新增、更新、删除三类；变短与清空并入更新，用说明区分
		status, detail := "无变化", ""
		if needWrite {
			rep.FilesChanged++
			if !dstExists {
				status = "新增"
				detail = scan.FormatSize(uint64(f.Size))
			} else {
				status = "更新"
				if changedBytes > 0 {
					detail = fmt.Sprintf("变化 %s / 共 %s", scan.FormatSize(changedBytes), scan.FormatSize(uint64(f.Size)))
				} else {
					detail = "截断到 " + scan.FormatSize(uint64(f.Size))
				}
			}
		}
		// 整行一次写出：stdout 与 stderr 由不同协程落盘，分段写会被另一路插入
		var line strings.Builder
		fmt.Fprintf(&line, "[%d/%d] %s  %s", i+1, total, status, f.Rel)
		if srcWhy != "" {
			fmt.Fprintf(&line, "  （%s）", srcWhy)
		}
		if detail != "" {
			fmt.Fprintf(&line, "  %s", detail)
		}
		line.WriteString("\n")
		fmt.Fprint(out, line.String())

		if needWrite {
			rep.BytesWritten += changedBytes
			if !o.DryRun {
				var srcTruth *index.File
				if !copied {
					if err := o.guardWriteTarget(absDstFile, srcRoot, dstRoot); err != nil {
						return nil, err
					}
					if err := ensureDistinct(absSrcFile, absDstFile); err != nil {
						return nil, err
					}
					// 区间是按扫描时的源状态算的；源文件在运行期间被改写时，
					// 读到的字节与区间不再是同一份内容，写下去就是新旧混杂。
					if err := ensureSourceUnchanged(absSrcFile, f); err != nil {
						return nil, fmt.Errorf("写入 %s 前复核失败: %w", f.Rel, err)
					}
					// 区间写入只覆盖变化块，其余字节沿用目标现状；目标如果在扫描后
					// 被改动过，沿用下来的就不再是索引描述的内容，必须中止重来。
					// 复核放在 copyRanges 打开目标句柄之后，避免检查与写入之间被替换。
					if err := copyRanges(absSrcFile, absDstFile, ranges, int64(newIdx.Size), f.MtimeNano, writeBase); err != nil {
						return nil, fmt.Errorf("写入 %s 失败%s: %w", f.Rel, o.protectHint(absDstFile), err)
					}
					rep.BytesRead += changedBytes
				}
				// 写后校验必须对照源文件的真实内容，而不是本轮使用的索引：
				// 源索引可能因「保时间戳的原地改写」与源文件实际内容不符，
				// 此时按索引写出的目标会与索引一致、却与源文件不一致。
				if o.Verify {
					// 整份重读目标可能持续数分钟，先出一行说明当前动作。
					// 带 [i/N] 与结果行同号：界面就地替换同一行显示「校验」，完成行再替换回来。
					fmt.Fprintf(out, "[%d/%d] %s  %s  %s\n", i+1, total, VerifyMarker, f.Rel, scan.FormatSize(uint64(newIdx.Size)))
					got, err := scan.ScanFull(absDstFile, o.LB, o.SB, w)
					if err != nil {
						return nil, fmt.Errorf("校验 %s 失败: %w", f.Rel, err)
					}
					rep.BytesRead += got.ScannedBytes
					if !copied {
						truth, err := scan.ScanFull(absSrcFile, o.LB, o.SB, w)
						if err != nil {
							return nil, fmt.Errorf("校验 %s 失败: %w", f.Rel, err)
						}
						rep.BytesRead += truth.ScannedBytes
						srcTruth = truth.New
					} else {
						srcTruth = newIdx
					}
					if !got.New.EqualContent(srcTruth) {
						return nil, fmt.Errorf("校验失败：%s 写入后内容与源文件不一致（源索引可能已过期，请用 --full 重新比对）", f.Rel)
					}
				}
			}
		}
		if o.DryRun {
			markDone(i+1, f.Rel)
			continue
		}

		// 只在索引缺失、失效或文件实际写入时保存；未变化文件不重写索引。
		if !srcFresh {
			if err := saveIndex(srcStore, f.Rel, newIdx, f.MtimeNano); err != nil {
				return nil, err
			}
		}
		if needWrite || (dstExists && !dstFresh) {
			dstMtime := f.MtimeNano
			if st, err := os.Stat(absDstFile); err == nil {
				dstMtime = st.ModTime().UnixNano()
			}
			if err := saveIndex(dstStore, f.Rel, newIdx, dstMtime); err != nil {
				return nil, err
			}
		}
		markDone(i+1, f.Rel)
	}

	// 输出目录里多出来的文件按镜像语义删除。默认先移入输出侧回收站，
	// 保留反悔余地；失去反悔能力需要显式 NoTrash。
	var trash string
	if !o.DryRun {
		var err error
		if trash, err = o.trashDir(); err != nil {
			return nil, err
		}
	}
	for j, f := range dels {
		abs := filepath.Join(o.Target, filepath.FromSlash(f.Rel))
		idx := len(srcFiles) + j + 1
		rep.FilesDeleted++
		fmt.Fprintf(out, "[%d/%d] 删除  %s  （源端已不存在）\n", idx, total, f.Rel)
		if o.DryRun {
			markDone(idx, f.Rel)
			continue
		}
		if err := o.guardTarget(abs, srcRoot, dstRoot); err != nil {
			return nil, err
		}
		if o.NoTrash {
			if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("删除 %s 失败%s: %w", f.Rel, o.protectHint(abs), err)
			}
		} else if err := moveToTrash(abs, trash, f.Rel); err != nil {
			return nil, fmt.Errorf("删除 %s 失败%s: %w", f.Rel, o.protectHint(abs), err)
		}
		_ = dstStore.Delete(f.Rel)
		markDone(idx, f.Rel)
	}
	// 两侧索引都收缩到源文件集合，避免残留条目
	if !o.DryRun {
		for _, st := range []*index.Store{srcStore, dstStore} {
			list, err := st.List()
			if err != nil {
				continue
			}
			for _, rel := range list {
				if !inSrc[scan.PathKey(rel)] {
					_ = st.Delete(rel)
				}
			}
		}
	}
	return rep, nil
}

// trashDir 返回本轮运行的回收站目录：输出目录下 .blocksync/trash/<时间戳>。
// 放在输出侧是因为只有输出侧会被删除，且删除与改名在同一卷上，代价与删除相当。
func (o *Options) trashDir() (string, error) {
	if o.NoTrash {
		return "", nil
	}
	parent := filepath.Join(state.Dir(o.Target), "trash")
	pruneTrash(parent, time.Now())
	root := filepath.Join(parent, time.Now().Format("20060102-150405"))
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("无法建立回收站 %s（可加 --no-trash 直接删除）: %w", root, err)
	}
	return root, nil
}

// trashKeepDays 回收站保留天数；超期批次在下次删除前整体清理。
const trashKeepDays = 30

// pruneTrash 删除过期批次的回收站；目录名是批次创建时间，不解析时按修改时间。
func pruneTrash(parent string, now time.Time) {
	ents, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(parent, e.Name())
		t, err := time.ParseInLocation("20060102-150405", e.Name(), time.Local)
		if err != nil {
			if info, ierr := e.Info(); ierr == nil {
				t = info.ModTime()
			}
		}
		if !t.IsZero() && now.Sub(t) > trashKeepDays*24*time.Hour {
			_ = os.RemoveAll(p)
		}
	}
}

// moveToTrash 把待删除文件改名到回收站，保留相对路径层级，同名时加序号。
// 改名失败（跨卷、无权限）时返回错误而不是退回直接删除：删除不可逆，
// 宁可中止让调用方决定，也不在没有提示的情况下抹掉数据。
func moveToTrash(abs, trashRoot, rel string) error {
	if err := os.MkdirAll(trashRoot, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(trashRoot, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	for i := 1; ; i++ {
		err := os.Rename(abs, dst)
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		dst = filepath.Join(trashRoot, fmt.Sprintf("%s.%d", filepath.FromSlash(rel), i))
	}
}

// ---------- 源目录保护 ----------

// skippedPrefixes 把输入侧被跳过的条目整理成删除豁免集合。
// 目录条目以 / 结尾，代表整棵子树在源侧不可见。
func skippedPrefixes(skipped []string) map[string]bool {
	if len(skipped) == 0 {
		return nil
	}
	m := make(map[string]bool, len(skipped))
	for _, s := range skipped {
		s = strings.TrimSuffix(strings.TrimSpace(s), "/")
		if s == "" {
			continue
		}
		m[scan.PathKey(s)] = true
	}
	return m
}

// hiddenFromSource 判断输出侧的相对路径是否落在输入侧被跳过的条目之下。
// 源侧没有可比对象（符号链接、联接点、被排除项），删掉输出侧内容不可恢复，
// 因此这些路径一律不进入删除清单。
func hiddenFromSource(key string, skip map[string]bool) bool {
	for p := key; ; {
		if skip[p] {
			return true
		}
		i := strings.LastIndexByte(p, '/')
		if i < 0 {
			return false
		}
		p = p[:i]
	}
}

// ensureSourceUnchanged 在按区间读取源文件之前复核它仍与扫描时的元数据一致。
// 区间是按扫描那一刻的内容算出来的；源文件若在运行期间被改写，读到的字节
// 就与区间不再对应，写出去的目标会是新旧混杂的内容。
func ensureSourceUnchanged(path string, scanned scan.Entry) error {
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("源文件在扫描后已不可访问: %w", err)
	}
	if st.Size() != scanned.Size || st.ModTime().UnixNano() != scanned.MtimeNano {
		return fmt.Errorf("源文件在运行期间被改动，请停止修改后重新执行")
	}
	return nil
}

// CheckRoots 校验两个目录既不重合也不互相包含。任何“输出目录套着输入目录”
// 的配置都会让镜像删除波及源文件，因此在动手前一律拒绝。
func CheckRoots(src, dst string) error {
	s, err := canonicalPath(src)
	if err != nil {
		return err
	}
	d, err := canonicalPath(dst)
	if err != nil {
		return err
	}
	switch {
	case s == d:
		return fmt.Errorf("输入目录与输出目录相同：%s", src)
	case isWithin(s, d):
		return fmt.Errorf("输出目录位于输入目录之内（%s 在 %s 里），会破坏输入目录", dst, src)
	case isWithin(d, s):
		return fmt.Errorf("输出目录包含输入目录（%s 在 %s 里），镜像删除会删掉输入目录中的文件", src, dst)
	}
	return nil
}

// canonicalPath 规范化路径：拿句柄解析联接后的最终位置，Windows 下统一大小写，
// 使两个指向同一位置的不同写法可以比较；解析失败直接报错。
func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return resolvePath(abs)
}

// resolvePath 返回路径的最终位置；末级不存在时以最近的已存在上级为基准拼接剩余部分。
func resolvePath(abs string) (string, error) {
	cur := filepath.Clean(abs)
	rest := ""
	for {
		final, _, exists, err := probePath(cur)
		if err != nil {
			return "", fmt.Errorf("解析路径 %s 失败: %w", abs, err)
		}
		if exists {
			return normalizePath(filepath.Join(final, rest)), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("无法解析路径: %s", abs)
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func normalizePath(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

func isWithin(root, p string) bool {
	if p == root {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(root, sep) {
		root += sep
	}
	return strings.HasPrefix(p, root)
}

// guardTarget 在每次删除前独立校验：不得落在输入目录，且必须在输出目录内。
func (o *Options) guardTarget(abs, srcRoot, dstRoot string) error {
	return guardLocation(abs, srcRoot, dstRoot, false)
}

// protectHint 返回写入失败时的补充说明：目标落在只读占用目录内时注明原因。
// 判定本身由系统在打开文件时完成，这里只负责把拒绝访问翻译成人话。
func (o *Options) protectHint(abs string) string {
	p := normalizePath(abs)
	for _, root := range o.protected {
		if isWithin(root, p) {
			return "（该目录处于只读保护，写入被拒绝）"
		}
	}
	return ""
}

// guardWriteTarget 在每次写入前校验位置，并拒绝有多个硬链接的目标文件：
// 写入这类文件会改动同一份数据的其他路径。
func (o *Options) guardWriteTarget(abs, srcRoot, dstRoot string) error {
	return guardLocation(abs, srcRoot, dstRoot, true)
}

// guardLocation 按句柄解析出的最终路径校验位置；解析失败一律中止，不再按字符串路径放行。
func guardLocation(abs, srcRoot, dstRoot string, forWrite bool) error {
	final, links, exists, err := probePath(abs)
	if err != nil {
		return fmt.Errorf("无法确认 %s 的实际位置: %w", abs, err)
	}
	if exists {
		final = normalizePath(final)
	} else if final, err = resolvePath(abs); err != nil {
		return err
	}
	if isWithin(srcRoot, final) {
		return fmt.Errorf("已阻止写入 %s：该路径位于输入目录内，疑似输入/输出目录嵌套", abs)
	}
	if !isWithin(dstRoot, final) {
		return fmt.Errorf("已阻止写入 %s：该路径不在输出目录内", abs)
	}
	if forWrite && exists && links > 1 {
		return fmt.Errorf("已阻止写入 %s：该文件有 %d 个硬链接，写入会改动同一份数据的其他路径", abs, links)
	}
	return nil
}

// ensureDistinct 阻止把与源文件同一份数据（硬链接等）的目标文件当作可写对象。
func ensureDistinct(srcPath, dstPath string) error {
	si, err := os.Stat(srcPath)
	if err != nil {
		return err
	}
	di, err := os.Stat(dstPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if os.SameFile(si, di) {
		return fmt.Errorf("源文件与目标文件是同一份数据，已阻止写入：%s", dstPath)
	}
	return nil
}

// buildPlan 只按文件列表估算本次同步，不读取文件内容。
func buildPlan(o Options, srcFiles []scan.Entry, dstMap map[string]scan.Entry, dels []scan.Entry, dstStore *index.Store) Plan {
	p := Plan{Source: o.Source, Target: o.Target}
	if _, err := os.Stat(dstStore.Root()); errors.Is(err, os.ErrNotExist) {
		p.FirstRun = true
	}
	for _, f := range srcFiles {
		d, ok := dstMap[scan.PathKey(f.Rel)]
		switch {
		case !ok:
			p.NewFiles++
			p.NewBytes += f.Size
			addName(&p.NewNames, f.Rel)
		case d.Size != f.Size:
			// 长度不同：写入后按源长度截断或扩写，归入大小变化
			p.ResizedFiles++
			p.ResizedBytes += f.Size
			addName(&p.ChangedNames, f.Rel)
		default:
			p.CompareFiles++
			addName(&p.ChangedNames, f.Rel)
		}
	}
	for _, f := range dels {
		p.DeleteBytes += f.Size
		addName(&p.DeleteNames, f.Rel)
	}
	p.DeleteFiles = len(dels)
	return p
}

// checkMassDelete 在删除数量异常时中止，用于拦截方向写反或根目录选错。
func (o *Options) checkMassDelete(deletes, total int) error {
	if o.AllowMassDelete || deletes == 0 {
		return nil
	}
	limit := total / 100
	if limit < 100 {
		limit = 100
	}
	if deletes > limit {
		return fmt.Errorf("本次将删除 %d 个文件（输入目录共 %d 个），超过安全上限 %d。请先确认方向与两个目录无误，再加 --allow-mass-delete 重新执行", deletes, total, limit)
	}
	return nil
}

// saveIndex 把索引按给定修改时间落盘。索引对象在本轮文件处理中不再被复用，
// 因此直接改写时间字段，不再为整份索引额外复制一份。
func saveIndex(store *index.Store, rel string, f *index.File, mtime int64) error {
	f.MtimeNano = mtime
	return store.Save(rel, f)
}

// copyRanges 按区间从源文件复制到目标文件，最后截断到源长度并还原修改时间。
// expect 非空时，在打开目标句柄之后立刻复核其大小与修改时间仍与用于计算区间的
// 索引一致：句柄已打开，复核与写入之间不再有可被替换的窗口。
func copyRanges(srcPath, dstPath string, ranges []scan.Range, size int64, mtimeNano int64, expect *index.File) error {
	sf, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer sf.Close()
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	df, err := os.OpenFile(dstPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	if expect != nil {
		st, statErr := df.Stat()
		if statErr != nil {
			df.Close()
			return statErr
		}
		if uint64(st.Size()) != expect.Size || st.ModTime().UnixNano() != expect.MtimeNano {
			df.Close()
			return fmt.Errorf("目标文件在扫描后被改动，为避免写出新旧混杂的内容已停止，请重新执行")
		}
	}
	buf := make([]byte, copyChunk)
	for _, r := range ranges {
		var done uint64
		for done < r.Len {
			n := uint64(len(buf))
			if n > r.Len-done {
				n = r.Len - done
			}
			off := int64(r.Off + done)
			if _, err := sf.ReadAt(buf[:n], off); err != nil {
				df.Close()
				return fmt.Errorf("读取源文件偏移 %d 失败（文件可能被截短）: %w", off, err)
			}
			if _, err := df.WriteAt(buf[:n], off); err != nil {
				df.Close()
				return err
			}
			done += n
		}
	}
	if err := df.Truncate(size); err != nil {
		df.Close()
		return err
	}
	if err := df.Sync(); err != nil {
		df.Close()
		return err
	}
	if err := df.Close(); err != nil {
		return err
	}
	if mtimeNano != 0 {
		t := time.Unix(0, mtimeNano)
		_ = os.Chtimes(dstPath, t, t)
	}
	return nil
}
