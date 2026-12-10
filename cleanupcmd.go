package main

// The cleanup subcommand (plan §8.6): list level-4 version folders
// that are older than the keep window or beyond the per-group keep
// count. DEFAULT IS DRY-RUN — nothing is moved unless -confirm is
// given AND the operator types the confirmation; even then versions
// are moved into the trash area (physical deletion happens later via
// the trash retention mechanism), never deleted in place. Sealed
// versions need a second, explicit confirmation. Parent directories
// are never removed automatically.

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"version-relay/internal/audit"
	"version-relay/internal/cleanup"
	"version-relay/internal/config"
	"version-relay/internal/diffstore"
	"version-relay/internal/seal"
	"version-relay/internal/store"
	"version-relay/internal/upload"
)

func cmdCleanup(args []string) int {
	fset := flag.NewFlagSet("cleanup", flag.ContinueOnError)
	cfgPath := fset.String("config", "", "配置文件路径（默认: exe 同目录 version-relay.yaml）")
	days := fset.Int("days", -1, "保留天数：最新文件超过该天数的版本入选（-1 = 用配置 cleanup.default_keep_days）")
	keep := fset.Int("keep", 0, "每组（业务线/批次/类型）至少保留最近 N 个版本，超出的入选（0 = 不按个数）")
	confirm := fset.Bool("confirm", false, "真正执行（把入选版本移入回收区）；不加此参数只预演")
	if err := fset.Parse(args); err != nil {
		return 2
	}
	explicit := *cfgPath != ""
	path := *cfgPath
	if path == "" {
		p, err := defaultConfigPath()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 1
		}
		path = p
	}
	cfg, err := config.Load(path, explicit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置加载失败: %v\n", err)
		return 1
	}
	// D26: the trash area lives under data_dir while the versions
	// live under the storage root. Moving a version into the trash
	// is only the cheap atomic rename the design promises (§8.6)
	// when both sit on the same volume; cross-volume it silently
	// degrades to a full copy of a possibly multi-GB tree (or a
	// half-copied tree on failure). Refuse up front instead.
	if !sameVolumeFn(cfg.Storage.DataDir, cfg.Storage.Root) {
		fmt.Fprintf(os.Stderr, "回收区所在数据目录（%s）与存储根（%s）不在同一磁盘卷，移入回收区将退化为全量复制。\n", cfg.Storage.DataDir, cfg.Storage.Root)
		fmt.Fprintln(os.Stderr, "请把 data_dir 配置到与存储根相同的盘符/卷后再运行 cleanup。")
		return 1
	}
	keepDays := *days
	if keepDays < 0 {
		keepDays = cfg.Cleanup.DefaultKeepDays
	}

	st, err := store.New(cfg.Storage.Root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开存储根失败: %v\n", err)
		return 1
	}
	seals, err := seal.New(filepath.Join(cfg.Storage.DataDir, "seals"), st, cfg.Seal.ManifestFileName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开封版状态失败: %v\n", err)
		return 1
	}

	now := time.Now()
	all, skipped, err := cleanup.Scan(cfg.Storage.Root, seals)
	if err != nil {
		fmt.Fprintf(os.Stderr, "扫描失败: %v\n", err)
		return 1
	}
	for _, rel := range skipped {
		fmt.Printf("⚠ 已跳过链接/联接点目录（不计入清理范围）: %s\n", rel)
	}
	cands := cleanup.Select(all, keepDays, *keep, now)

	fmt.Printf("存储根: %s\n共 %d 个版本目录，入选清理 %d 个（保留天数 %d，每组保留最近 %d 个）\n",
		cfg.Storage.Root, len(all), len(cands), keepDays, *keep)
	var total int64
	sealedCount := 0
	for _, v := range cands {
		mark := ""
		ageNote := ""
		if v.Sealed {
			mark = " "
			sealedCount++
			if !v.SealedAt.IsZero() {
				ageNote = fmt.Sprintf("；封版时间 %s（已封版按封版时间判龄）", v.SealedAt.Format("2006-01-02"))
			}
		}
		fmt.Printf(" %s%s\n 最新文件 %s，%d 个文件，共 %.1f MiB；入选原因: %s%s\n",
			v.Rel, mark, v.Latest.Format("2006-01-02"), v.Files,
			float64(v.Size)/(1024*1024), v.Reason, ageNote)
		total += v.Size
	}
	if len(cands) == 0 {
		fmt.Println("没有入选的版本目录，未做任何改动。")
		return 0
	}
	fmt.Printf("入选合计 %.1f MiB。\n", float64(total)/(1024*1024))
	for _, parent := range cleanup.EmptyParentsHint(all, cands) {
		fmt.Printf("提示: 若全部执行，上级目录 %s 将变空（不会自动删除，请运维按需手工处理）。\n", parent)
	}

	if !*confirm {
		fmt.Println("以上为预演（dry-run），未移动任何文件。确认执行请加 -confirm（执行也只是移入回收区，可按保留期找回）。")
		return 0
	}

	reader := bufio.NewReader(os.Stdin)
	if !askYes(reader, fmt.Sprintf("确认把以上 %d 个版本目录移入回收区？输入 yes 继续: ", len(cands))) {
		fmt.Println("已取消，未做任何改动。")
		return 0
	}
	execSet := cands
	if sealedCount > 0 {
		fmt.Printf("其中包含 %d 个版本。输入「包括封版」连封版一并清理；直接回车则跳过已封版版本: ", sealedCount)
		if !readSealedConsent(reader) {
			var filtered []cleanup.VersionInfo
			for _, v := range cands {
				if !v.Sealed {
					filtered = append(filtered, v)
				}
			}
			execSet = filtered
			fmt.Printf("已跳过 %d 个已封版版本，本次执行 %d 个。\n", sealedCount, len(execSet))
		}
	}

	trashDir := filepath.Join(cfg.Storage.DataDir, "trash")
	aw, aerr := audit.NewDailyWriter(filepath.Join(cfg.Storage.DataDir, "logs"), "audit-")
	if aerr == nil {
		defer aw.Close()
	}
	moved, failed := 0, 0
	for _, v := range execSet {
		// rc5 §2.2(1): claim the session and register its pre-delete
		// capture before the move; the service captures it. This
		// process never opens the diff store.
		sess, err := upload.NewTrashSession(trashDir, "cleanup")
		if err != nil {
			fmt.Printf(" ✗ %s 移入回收区失败: %v\n", v.Rel, err)
			failed++
			continue
		}
		if rerr := diffstore.RegisterPendingCapture(filepath.Join(cfg.Storage.DataDir, "diff"), sess, v.Rel); rerr != nil {
			fmt.Printf(" ⚠ %s 删除前补拍登记失败（不影响清理）: %v\n", v.Rel, rerr)
		}
		dst, err := upload.MoveIntoTrashSession(trashDir, sess, v.Abs, v.Rel)
		if err != nil {
			_ = os.Remove(filepath.Join(cfg.Storage.DataDir, "diff", "pending_capture", sess+".json"))
			fmt.Printf(" ✗ %s 移入回收区失败: %v\n", v.Rel, err)
			failed++
			continue
		}
		if v.Sealed {
			// The seal record keys on the relative path; the folder is
			// gone from the tree, so drop the record with it.
			_ = seals.Forget(v.Rel)
		}
		fmt.Printf(" ✓ %s → %s\n", v.Rel, dst)
		if aw != nil {
			// S8-1 (0.8.2): JSON audit record.
			aw.WriteRecord(audit.Record{
				Login: "-", Name: "console", IP: "-",
				Action: "清理", Object: v.Rel, Result: "成功（移入回收区）",
			})
		}
		moved++
	}
	fmt.Printf("完成: 移入回收区 %d 个，失败 %d 个。回收区内容保留 %d 天后由服务清理任务物理删除（storage.trash_retention_days）。\n",
		moved, failed, cfg.Storage.TrashRetentionDays)
	if failed > 0 {
		return 1
	}
	return 0
}

// askYes reads one line and reports whether it is exactly "yes"
// (case-insensitive, trimmed).
func askYes(reader *bufio.Reader, prompt string) bool {
	fmt.Print(prompt)
	line, _ := reader.ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "yes")
}

// sameVolumeFn is the D26 same-volume check, a seam for tests.
var sameVolumeFn = config.SameVolume

// readSealedConsent reads the operator's answer to the sealed-
// version prompt: only the exact phrase 「包括封版」 includes sealed
// versions in the execution set. The comparison is byte-exact
// UTF-8, which is why the console input code page matters
// (disposition D30): under CP936 the same keystrokes arrive as GBK
// bytes and never match — initConsoleCodePage (main.go) is the fix,
// this function is where the failure used to live.
func readSealedConsent(reader *bufio.Reader) bool {
	line, _ := reader.ReadString('\n')
	return strings.TrimSpace(line) == "包括封版"
}
