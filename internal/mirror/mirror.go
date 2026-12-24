// 目录到目录的增量镜像：有文件系统变更凭据支撑时跳过未变侧读取、
// 复用已校验索引并只校验写入区间，否则退回两侧整份读取与整份校验。
package mirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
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

// VerifyMarker 是写后复读校验行的状态词：写入结束后复读校验目标文件，
// 有目标凭据时只复读实际写入的区间，否则整份复读，界面据此提示正在校验。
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
	DryRun   bool
	Excludes []string
	Out      io.Writer

	// AllowMassDelete 允许一次删除超过安全上限的数量的文件。
	AllowMassDelete bool
	// Confirm 写入前征求用户同意；为 nil 表示不询问。
	Confirm func(Plan) (bool, error)
	// ConfirmAlways 为真时每次真实写入前都要求确认，不再仅限首次/删除/输入为空。
	// 命令行始终开启；dry-run 不写盘，不需要确认。
	ConfirmAlways bool

	// ExpectSrc/ExpectDst 是界面声明的期望方向；非空时要求与本次参数逐字有序一致。
	// Ctx 取消时中止本次运行并返回 ErrAborted；为 nil 表示不可取消。
	Ctx context.Context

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
	// SrcEmpty 输入目录没有任何数据文件：本次同步等于清空输出，必须让人看见。
	SrcEmpty bool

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

// ErrAborted 运行中收到取消请求：已写入的部分不回滚，重新运行会继续补齐。
var ErrAborted = errors.New("已取消：已写入的部分不回滚，重新运行会继续补齐")

// NeedsConfirm 首次同步、含删除、或输入为空（等于清空输出）时确认。
// 三者都只依赖计数与目录存在性，不做任何比较。
func (p Plan) NeedsConfirm() bool {
	return p.FirstRun || p.DeleteFiles > 0 || p.SrcEmpty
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
	if p.SrcEmpty {
		b.WriteString("输入目录没有任何数据文件：本次会清空输出目录\n")
	}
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
// 运行中 Ctx 被取消时返回 ErrAborted，底层 I/O 的取消错误都在此归并。
func Run(o Options) (*Report, error) {
	if o.Ctx == nil {
		o.Ctx = context.Background()
	}
	rep, err := runSync(o)
	if err != nil && o.Ctx.Err() != nil && !errors.Is(err, ErrCancelled) {
		return nil, ErrAborted
	}
	return rep, err
}

func runSync(o Options) (*Report, error) {
	if o.Ctx.Err() != nil {
		return nil, o.Ctx.Err()
	}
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
		return nil, fmt.Errorf("块大小非法：读取块 %d 必须大于细块 %d 且能被其整除", o.LB, o.SB)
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

	dstStore := index.NewStore(state.Dir(o.Target))
	verStore := newVerifiedStore(state.Dir(o.Target))

	srcFiles, dstFiles, skipped, err := walkBoth(o.Ctx, o.Source, o.Target, o.Excludes)
	if err != nil {
		return nil, err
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
	wSrc := scan.Workers(o.Workers)
	wDst := scan.Workers(o.Workers)

	plan := buildPlan(o, srcFiles, dstMap, dels)
	if !o.DryRun {
		if err := o.checkMassDelete(len(dels), len(srcFiles)); err != nil {
			return nil, err
		}
		if o.Confirm != nil && (o.ConfirmAlways || plan.NeedsConfirm()) {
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
		if o.Ctx.Err() != nil {
			return nil, o.Ctx.Err()
		}
		rep.FilesScanned++
		absSrcFile := filepath.Join(o.Source, filepath.FromSlash(f.Rel))
		absDstFile := filepath.Join(o.Target, filepath.FromSlash(f.Rel))

		dstEntry, dstExists := dstMap[scan.PathKey(f.Rel)]
		var storedIdx *index.File
		if dstExists {
			if idx, err := dstStore.Load(f.Rel); err == nil {
				storedIdx = idx
			}
		}
		var state *verifiedState
		if dstExists {
			if st, err := verStore.Load(f.Rel); err == nil {
				state = st
			}
		}
		srcStamp := scan.QueryChangeStamp(o.Ctx, absSrcFile)
		dstStamp := scan.ChangeStamp{}
		if dstExists {
			dstStamp = scan.QueryChangeStamp(o.Ctx, absDstFile)
		}
		srcUnchanged := state != nil && state.srcProof(storedIdx, srcStamp, o.LB, o.SB)
		dstUnchanged := dstExists && state != nil && state.dstProof(storedIdx, dstStamp, o.LB, o.SB)

		// 两侧都已证明自上次校验后未变：不读内容、不重写索引，直接报告无变化。
		if dstExists && srcUnchanged && dstUnchanged {
			fmt.Fprintf(out, "[%d/%d] 无变化  %s\n", i+1, total, f.Rel)
			markDone(i+1, f.Rel)
			continue
		}

		// 整文件读取开始前先出一行：大文件要读几分钟，否则界面只有开始提示。
		// 目标缺失时那一遍读就是复制本身，状态词用「复制」。
		readSize := f.Size
		if dstExists && dstEntry.Size > readSize {
			readSize = dstEntry.Size
		}
		if readSize > 0 {
			marker := CalcMarker
			if !dstExists {
				marker = CopyMarker
			}
			fmt.Fprintf(out, "[%d/%d] %s  %s  %s\n", i+1, total, marker, f.Rel, scan.FormatSize(uint64(readSize)))
		}

		var (
			srcIdx        *index.File
			dstIdx        *index.File
			srcTruthStamp scan.ChangeStamp
			dstTruthStamp scan.ChangeStamp
			copied        bool
			fused         *scan.UpdateResult
			fusedHandle   *scan.File
		)
		if !dstExists {
			if o.DryRun {
				// dry-run 且目标缺失：只扫描源文件。
				sres, st, err := scanStamped(o.Ctx, absSrcFile, o.LB, o.SB, wSrc)
				if err != nil {
					if o.Ctx.Err() != nil {
						return nil, o.Ctx.Err()
					}
					return nil, fmt.Errorf("比对 %s 失败: %w", f.Rel, err)
				}
				srcIdx = sres.New
				srcTruthStamp = st
				rep.BytesRead += sres.ScannedBytes
			}
		} else {
			switch {
			case srcUnchanged:
				// 源侧未变：已存索引就是当前源内容，只重扫目标。
				srcIdx = storedIdx
				srcTruthStamp = srcStamp
				dres, st, err := scanStamped(o.Ctx, absDstFile, o.LB, o.SB, wDst)
				if err != nil {
					if o.Ctx.Err() != nil {
						return nil, o.Ctx.Err()
					}
					return nil, fmt.Errorf("读取目标文件 %s 失败: %w", f.Rel, err)
				}
				dstIdx = dres.New
				dstTruthStamp = st
				rep.BytesRead += dres.ScannedBytes
			case dstUnchanged:
				// 目标侧未变：已存索引就是当前目标内容，只重扫源。
				// 目标证明成立时一边扫描源一边写变化区间，避免复制阶段重读源文件。
				dstIdx = storedIdx
				dstTruthStamp = dstStamp
				if !o.DryRun && storedIdx != nil && dstTruthStamp.Valid {
					if err := o.guardWriteTarget(absDstFile, srcRoot, dstRoot); err != nil {
						return nil, err
					}
					if err := ensureDistinct(absSrcFile, absDstFile); err != nil {
						return nil, err
					}
					if err := ensureSourceUnchanged(absSrcFile, f); err != nil {
						return nil, fmt.Errorf("写入 %s 前复核失败: %w", f.Rel, err)
					}
					df, openErr := scan.OpenFileWriteLocked(o.Ctx, absDstFile)
					if openErr == nil {
						cur := df.ChangeStamp()
						if !cur.Valid {
							df.Close()
							dstTruthStamp = scan.ChangeStamp{}
						} else if !cur.Equal(dstTruthStamp) {
							df.Close()
							return nil, fmt.Errorf("写入 %s 失败: 目标文件在扫描后被改动，为避免写出新旧混杂的内容已停止，请重新执行", f.Rel)
						} else {
							srcBefore := scan.QueryChangeStamp(o.Ctx, absSrcFile)
							res, copyErr := scan.CopyChanges(o.Ctx, absSrcFile, df, storedIdx, o.LB, o.SB, wSrc)
							if copyErr != nil {
								df.Close()
								return nil, fmt.Errorf("写入 %s 失败%s: %w", f.Rel, o.protectHint(absDstFile), copyErr)
							}
							srcAfter := scan.QueryChangeStamp(o.Ctx, absSrcFile)
							if srcBefore.Valid && srcAfter.Valid {
								if !srcBefore.Equal(srcAfter) {
									df.Close()
									return nil, fmt.Errorf("写入 %s 失败: 源文件在运行期间被改动", f.Rel)
								}
								srcTruthStamp = srcAfter
							} else {
								srcTruthStamp = scan.ChangeStamp{}
							}
							fused = res
							fusedHandle = df
							srcIdx = res.New
							rep.BytesRead += res.ScannedBytes
						}
					}
				}
				if fused != nil {
					break
				}
				sres, st, err := scanStamped(o.Ctx, absSrcFile, o.LB, o.SB, wSrc)
				if err != nil {
					if o.Ctx.Err() != nil {
						return nil, o.Ctx.Err()
					}
					return nil, fmt.Errorf("比对 %s 失败: %w", f.Rel, err)
				}
				srcIdx = sres.New
				srcTruthStamp = st
				rep.BytesRead += sres.ScannedBytes
			default:
				sres, dres, ss, ds, err := scanPairStamped(o.Ctx, f.Rel, absSrcFile, absDstFile, o.LB, o.SB, wSrc, wDst)
				if err != nil {
					if o.Ctx.Err() != nil {
						return nil, o.Ctx.Err()
					}
					return nil, err
				}
				srcIdx = sres.New
				dstIdx = dres.New
				srcTruthStamp = ss
				dstTruthStamp = ds
				rep.BytesRead += sres.ScannedBytes + dres.ScannedBytes
			}
		}

		var (
			ranges []scan.Range
			newIdx *index.File
		)
		if fused != nil {
			ranges = fused.Ranges
			newIdx = fused.New
		} else if !dstExists && !o.DryRun {
			// 目标缺失：一遍读取同时算哈希并复制，避免读两遍源文件。
			if err := o.guardWriteTarget(absDstFile, srcRoot, dstRoot); err != nil {
				return nil, err
			}
			if err := ensureDistinct(absSrcFile, absDstFile); err != nil {
				return nil, err
			}
			srcBefore := scan.QueryChangeStamp(o.Ctx, absSrcFile)
			nf, err := scan.CopyFull(o.Ctx, absSrcFile, absDstFile, o.LB, o.SB, wSrc)
			if err != nil {
				return nil, fmt.Errorf("写入 %s 失败%s: %w", f.Rel, o.protectHint(absDstFile), err)
			}
			srcAfter := scan.QueryChangeStamp(o.Ctx, absSrcFile)
			if srcBefore.Valid && srcAfter.Valid {
				if !srcBefore.Equal(srcAfter) {
					return nil, fmt.Errorf("写入 %s 失败: 源文件在运行期间被改动", f.Rel)
				}
				srcTruthStamp = srcAfter
			} else {
				srcTruthStamp = scan.ChangeStamp{}
			}
			newIdx = nf
			copied = true
			rep.BytesRead += nf.Size
		} else {
			ranges = scan.Diff(srcIdx, dstIdx)
			newIdx = srcIdx
		}

		changedBytes := rangeBytes(ranges)
		if copied {
			changedBytes = newIdx.Size
		}
		// 目标缺失或长度不同时，即使没有变化块也要写一次：覆盖空文件与截断到 0 的情况
		needWrite := changedBytes > 0 || !dstExists || (dstIdx != nil && dstIdx.Size != newIdx.Size)

		// 结果只有新增、更新、删除三类；变短与清空并入更新，用说明区分
		status, detail := "无变化", ""
		if needWrite {
			rep.FilesChanged++
			if !dstExists {
				status = "新增"
				detail = scan.FormatSize(newIdx.Size)
			} else {
				status = "更新"
				if changedBytes > 0 {
					detail = fmt.Sprintf("变化 %s / 共 %s", scan.FormatSize(changedBytes), scan.FormatSize(newIdx.Size))
				} else {
					detail = "截断到 " + scan.FormatSize(newIdx.Size)
				}
			}
		}
		// 整行一次写出：stdout 与 stderr 由不同协程落盘，分段写会被另一路插入
		var line strings.Builder
		fmt.Fprintf(&line, "[%d/%d] %s  %s", i+1, total, status, f.Rel)
		if detail != "" {
			fmt.Fprintf(&line, "  %s", detail)
		}
		line.WriteString("\n")
		fmt.Fprint(out, line.String())

		var dstVerifiedStamp scan.ChangeStamp
		if needWrite {
			rep.BytesWritten += changedBytes
			if !o.DryRun {
				if fused != nil {
					df := fusedHandle
					fusedHandle = nil
					fmt.Fprintf(out, "[%d/%d] %s  %s  %s\n", i+1, total, VerifyMarker, f.Rel, scan.FormatSize(newIdx.Size))
					n, verr := df.VerifyRanges(newIdx, ranges, wDst)
					rep.BytesRead += n
					if verr != nil {
						df.Close()
						return nil, fmt.Errorf("校验失败：%s 写入后内容与源文件不一致: %w", f.Rel, verr)
					}
					st, serr := df.Stat()
					if serr != nil {
						df.Close()
						return nil, fmt.Errorf("校验 %s 失败: %w", f.Rel, serr)
					}
					if uint64(st.Size()) != newIdx.Size {
						df.Close()
						return nil, fmt.Errorf("校验失败：%s 写入后长度与源文件不一致", f.Rel)
					}
					finalStamp := df.ChangeStamp()
					if cerr := df.Close(); cerr != nil {
						return nil, fmt.Errorf("校验 %s 失败: %w", f.Rel, cerr)
					}
					after := scan.QueryChangeStamp(o.Ctx, absDstFile)
					if after.Valid && after.Size == newIdx.Size &&
						scan.SealedAfterClose(finalStamp, after) {
						dstVerifiedStamp = after
					}
					if !sourceStampMatches(o.Ctx, absSrcFile, srcTruthStamp) {
						return nil, fmt.Errorf("写入 %s 失败: 源文件在运行期间被改动", f.Rel)
					}
				} else if copied {
					// 新增文件已整份写入，复读整份目标校验并记录目标凭据。
					fmt.Fprintf(out, "[%d/%d] %s  %s  %s\n", i+1, total, VerifyMarker, f.Rel, scan.FormatSize(newIdx.Size))
					got, vst, err := scanStamped(o.Ctx, absDstFile, o.LB, o.SB, wDst)
					if err != nil {
						if o.Ctx.Err() != nil {
							return nil, o.Ctx.Err()
						}
						return nil, fmt.Errorf("校验 %s 失败: %w", f.Rel, err)
					}
					rep.BytesRead += got.ScannedBytes
					if !got.New.EqualContent(newIdx) {
						return nil, fmt.Errorf("校验失败：%s 写入后内容与源文件不一致", f.Rel)
					}
					dstVerifiedStamp = vst
					if !sourceStampMatches(o.Ctx, absSrcFile, srcTruthStamp) {
						return nil, fmt.Errorf("写入 %s 失败: 源文件在运行期间被改动", f.Rel)
					}
				} else {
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
					if !sourceStampMatches(o.Ctx, absSrcFile, srcTruthStamp) {
						return nil, fmt.Errorf("写入 %s 前复核失败: 源文件在运行期间被改动", f.Rel)
					}
					written := false
					// 目标未变有凭据支撑时，用排他写句柄锁住目标到校验结束，只复读实际写入区间。
					if dstTruthStamp.Valid && dstIdx != nil {
						df, openErr := scan.OpenFileWriteLocked(o.Ctx, absDstFile)
						if openErr == nil {
							cur := df.ChangeStamp()
							if !cur.Valid {
								df.Close()
							} else if !cur.Equal(dstTruthStamp) {
								df.Close()
								return nil, fmt.Errorf("写入 %s 失败: 目标文件在扫描后被改动，为避免写出新旧混杂的内容已停止，请重新执行", f.Rel)
							} else {
								if err := copyRangesViaHandle(o.Ctx, absSrcFile, df, ranges, int64(newIdx.Size), f.MtimeNano); err != nil {
									df.Close()
									return nil, fmt.Errorf("写入 %s 失败%s: %w", f.Rel, o.protectHint(absDstFile), err)
								}
								rep.BytesRead += changedBytes
								fmt.Fprintf(out, "[%d/%d] %s  %s  %s\n", i+1, total, VerifyMarker, f.Rel, scan.FormatSize(newIdx.Size))
								n, verr := df.VerifyRanges(newIdx, ranges, wDst)
								rep.BytesRead += n
								if verr != nil {
									df.Close()
									return nil, fmt.Errorf("校验失败：%s 写入后内容与源文件不一致: %w", f.Rel, verr)
								}
								st, serr := df.Stat()
								if serr != nil {
									df.Close()
									return nil, fmt.Errorf("校验 %s 失败: %w", f.Rel, serr)
								}
								if uint64(st.Size()) != newIdx.Size {
									df.Close()
									return nil, fmt.Errorf("校验失败：%s 写入后长度与源文件不一致", f.Rel)
								}
								finalStamp := df.ChangeStamp()
								if cerr := df.Close(); cerr != nil {
									return nil, fmt.Errorf("校验 %s 失败: %w", f.Rel, cerr)
								}
								// 关闭句柄时文件系统会追加一条关闭记录并推进 USN，
								// 必须在关闭之后重新查询；只有长度、mtime、ChangeTime
								// 均未变且 USN 未回落时，该凭据才仍代表刚校验过的内容。
								after := scan.QueryChangeStamp(o.Ctx, absDstFile)
								if after.Valid && after.Size == newIdx.Size &&
									scan.SealedAfterClose(finalStamp, after) {
									dstVerifiedStamp = after
								}
								written = true
							}
						}
					}
					if !written {
						// 无完整目标凭据或无法排他打开：沿用整份复读校验。
						if err := copyRanges(o.Ctx, absSrcFile, absDstFile, ranges, int64(newIdx.Size), f.MtimeNano, dstIdx); err != nil {
							return nil, fmt.Errorf("写入 %s 失败%s: %w", f.Rel, o.protectHint(absDstFile), err)
						}
						rep.BytesRead += changedBytes
						fmt.Fprintf(out, "[%d/%d] %s  %s  %s\n", i+1, total, VerifyMarker, f.Rel, scan.FormatSize(newIdx.Size))
						got, vst, err := scanStamped(o.Ctx, absDstFile, o.LB, o.SB, wDst)
						if err != nil {
							if o.Ctx.Err() != nil {
								return nil, o.Ctx.Err()
							}
							return nil, fmt.Errorf("校验 %s 失败: %w", f.Rel, err)
						}
						rep.BytesRead += got.ScannedBytes
						if !got.New.EqualContent(newIdx) {
							return nil, fmt.Errorf("校验失败：%s 写入后内容与源文件不一致", f.Rel)
						}
						dstVerifiedStamp = vst
					}
					if !sourceStampMatches(o.Ctx, absSrcFile, srcTruthStamp) {
						return nil, fmt.Errorf("写入 %s 失败: 源文件在运行期间被改动", f.Rel)
					}
				}
			}
		}
		if fusedHandle != nil {
			if cerr := fusedHandle.Close(); cerr != nil {
				return nil, fmt.Errorf("校验 %s 失败: %w", f.Rel, cerr)
			}
			fusedHandle = nil
			after := scan.QueryChangeStamp(o.Ctx, absDstFile)
			if after.Valid && after.Size == newIdx.Size &&
				scan.SealedAfterClose(dstTruthStamp, after) {
				dstTruthStamp = after
			} else {
				dstTruthStamp = scan.ChangeStamp{}
			}
		}
		if o.DryRun {
			markDone(i+1, f.Rel)
			continue
		}

		// 索引只服务 verify/repair 的自检：写入时落盘本轮内容；无写入但索引缺失、
		// 损坏或过期时借本次真实重扫结果自愈。
		if needWrite || !storedIdx.EqualContent(dstIdx) {
			dstMtime := f.MtimeNano
			if st, err := os.Stat(absDstFile); err == nil {
				dstMtime = st.ModTime().UnixNano()
			} else if dstVerifiedStamp.Valid {
				dstMtime = dstVerifiedStamp.MtimeNano
			}
			if err := saveIndex(dstStore, f.Rel, newIdx, dstMtime); err != nil {
				return nil, err
			}
		}
		// 只有两侧凭据都可用、且内容已确认一致时才落盘证明；任何一项缺失都清除旧状态。
		dstStateStamp := dstTruthStamp
		if needWrite {
			dstStateStamp = dstVerifiedStamp
		}
		stateOK := srcTruthStamp.Valid && dstStateStamp.Valid && newIdx != nil &&
			(needWrite || (dstIdx != nil && newIdx.EqualContent(dstIdx)))
		if stateOK {
			vs := &verifiedState{
				LB:     uint32(o.LB),
				SB:     uint32(o.SB),
				Digest: newIdx.ContentDigest(),
				Src:    srcTruthStamp,
				Dst:    dstStateStamp,
			}
			if err := verStore.Save(f.Rel, vs); err != nil {
				return nil, err
			}
		} else {
			_ = verStore.Delete(f.Rel)
		}
		markDone(i+1, f.Rel)
	}

	// 输出目录里多出来的文件按镜像语义删除，先移入输出侧回收站保留反悔余地。
	var trash string
	if !o.DryRun {
		var err error
		if trash, err = o.trashDir(); err != nil {
			return nil, err
		}
	}
	for j, f := range dels {
		if o.Ctx.Err() != nil {
			return nil, o.Ctx.Err()
		}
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
		if err := moveToTrash(abs, trash, f.Rel); err != nil {
			return nil, fmt.Errorf("删除 %s 失败%s: %w", f.Rel, o.protectHint(abs), err)
		}
		if err := dstStore.Delete(f.Rel); err != nil {
			return nil, fmt.Errorf("清理 %s 的索引失败: %w", f.Rel, err)
		}
		_ = verStore.Delete(f.Rel)
		markDone(idx, f.Rel)
	}
	// 目标索引与已验证状态收缩到源文件集合，避免残留条目
	if !o.DryRun {
		if list, err := dstStore.List(); err == nil {
			for _, rel := range list {
				if !inSrc[scan.PathKey(rel)] {
					_ = dstStore.Delete(rel)
				}
			}
		}
		if list, err := verStore.List(); err == nil {
			for _, rel := range list {
				if !inSrc[scan.PathKey(rel)] {
					_ = verStore.Delete(rel)
				}
			}
		}
	}
	return rep, nil
}

// walkBoth 并发扫描输入与输出目录，分别返回文件清单与跳过项。
func walkBoth(ctx context.Context, src, dst string, excludes []string) (srcFiles, dstFiles []scan.Entry, skipped []string, err error) {
	var wg sync.WaitGroup
	var srcErr, dstErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		srcFiles, skipped, srcErr = scan.WalkStats(ctx, src, excludes)
	}()
	go func() {
		defer wg.Done()
		dstFiles, dstErr = scan.Walk(ctx, dst, excludes)
	}()
	wg.Wait()
	if srcErr != nil {
		return nil, nil, nil, fmt.Errorf("扫描输入目录失败: %w", srcErr)
	}
	if dstErr != nil {
		return nil, nil, nil, fmt.Errorf("扫描输出目录失败: %w", dstErr)
	}
	return srcFiles, dstFiles, skipped, nil
}

// trashDir 返回本轮运行的回收站目录：输出目录下 .blocksync/trash/<时间戳>。
// 放在输出侧是因为只有输出侧会被删除，且删除与改名在同一卷上，代价与删除相当。
func (o *Options) trashDir() (string, error) {
	parent := filepath.Join(state.Dir(o.Target), "trash")
	pruneTrash(parent, time.Now())
	root := filepath.Join(parent, time.Now().Format("20060102-150405"))
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("无法建立回收站 %s: %w", root, err)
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

// rangeBytes 汇总一组变更区间的总字节数。
func rangeBytes(ranges []scan.Range) uint64 {
	var n uint64
	for _, r := range ranges {
		n += r.Len
	}
	return n
}

// buildPlan 只按文件列表估算本次同步，不读取文件内容。
func buildPlan(o Options, srcFiles []scan.Entry, dstMap map[string]scan.Entry, dels []scan.Entry) Plan {
	p := Plan{Source: o.Source, Target: o.Target}
	// 首次同步的判据是「输出侧一个数据文件都没有」，而不是「有没有索引目录」：
	// 反向同步时输出侧本来就没有自己的索引，用索引目录判定会把正常反向当成首次。
	p.FirstRun = len(dstMap) == 0 && len(srcFiles) > 0
	p.SrcEmpty = !p.FirstRun && len(srcFiles) == 0 && len(dstMap) > 0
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
func copyRanges(ctx context.Context, srcPath, dstPath string, ranges []scan.Range, size int64, mtimeNano int64, expect *index.File) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sf, err := scan.OpenFile(cctx, srcPath, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer sf.Close()
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	df, err := scan.OpenFile(cctx, dstPath, os.O_CREATE|os.O_RDWR, 0o644)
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
	if err := copyRangesBody(cctx, sf, df, ranges, size, mtimeNano); err != nil {
		df.Close()
		return err
	}
	return df.Close()
}

// copyRangesViaHandle 使用调用方已打开并锁定的目标句柄写入区间，句柄由调用方关闭。
func copyRangesViaHandle(ctx context.Context, srcPath string, df *scan.File, ranges []scan.Range, size int64, mtimeNano int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sf, err := scan.OpenFile(cctx, srcPath, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer sf.Close()
	return copyRangesBody(cctx, sf, df, ranges, size, mtimeNano)
}

// copyRangesBody 执行区间读取、写入、截断、落盘与还原修改时间，不负责关闭句柄。
func copyRangesBody(parent context.Context, sf, df *scan.File, ranges []scan.Range, size int64, mtimeNano int64) error {
	cctx, cancel := context.WithCancel(parent)
	defer cancel()
	var total uint64
	for _, r := range ranges {
		total += r.Len
	}
	if total <= copyChunk {
		// 小改动直接顺序拷贝，不起协程
		if len(ranges) > 0 {
			buf := scan.GetBuffer(copyChunk)
			defer scan.PutBuffer(buf)
			for _, r := range ranges {
				var done uint64
				for done < r.Len {
					n := uint64(len(buf))
					if n > r.Len-done {
						n = r.Len - done
					}
					off := int64(r.Off + done)
					if _, err := sf.ReadAt(buf[:n], off); err != nil {
						return fmt.Errorf("读取源文件偏移 %d 失败（文件可能被截短）: %w", off, err)
					}
					if _, err := df.WriteAt(buf[:n], off); err != nil {
						return err
					}
					done += n
				}
			}
		}
	} else {
		// 读源与写目标分成两个协程，多缓冲提前读取以持续供给写入。
		const inflight = 4
		type chunk struct {
			off int64
			buf []byte
			n   int
			err error
		}
		free := make(chan []byte, inflight)
		for i := 0; i < inflight; i++ {
			free <- scan.GetBuffer(copyChunk)
		}
		chunks := make(chan chunk, inflight)
		go func() {
			defer close(chunks)
			for _, r := range ranges {
				var done uint64
				for done < r.Len {
					n := uint64(copyChunk)
					if n > r.Len-done {
						n = r.Len - done
					}
					off := int64(r.Off + done)
					var buf []byte
					select {
					case buf = <-free:
					case <-cctx.Done():
						return
					}
					if _, err := sf.ReadAt(buf[:n], off); err != nil {
						scan.PutBuffer(buf)
						chunks <- chunk{err: fmt.Errorf("读取源文件偏移 %d 失败（文件可能被截短）: %w", off, err)}
						return
					}
					chunks <- chunk{off: off, buf: buf, n: int(n)}
					done += n
				}
			}
		}()
		var writeErr, readErr error
		for ch := range chunks {
			if ch.err != nil {
				if readErr == nil {
					readErr = ch.err
				}
				continue
			}
			if writeErr != nil {
				scan.PutBuffer(ch.buf)
				continue
			}
			if _, err := df.WriteAt(ch.buf[:ch.n], ch.off); err != nil {
				writeErr = err
				cancel()
				scan.PutBuffer(ch.buf)
				continue
			}
			free <- ch.buf
		}
		for {
			select {
			case b := <-free:
				scan.PutBuffer(b)
				continue
			default:
			}
			break
		}
		if writeErr != nil {
			return writeErr
		}
		if readErr != nil {
			return readErr
		}
	}
	if err := df.Truncate(size); err != nil {
		return err
	}
	if err := df.Sync(); err != nil {
		return err
	}
	if mtimeNano != 0 {
		if err := df.SetModTime(time.Unix(0, mtimeNano)); err != nil {
			return err
		}
	}
	return nil
}
