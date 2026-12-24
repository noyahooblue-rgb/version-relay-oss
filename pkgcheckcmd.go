package main

// The pkgcheck subcommand: after an upgrade, compare what 包内浏览 lists
// with what the real packages hold. Test packages are made by us and look
// the way we expect; the ones on site do not. It reads the packages only
// and prints numbers and reasons, no names, so that the output can be
// sent to someone outside.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"version-relay/internal/config"
	"version-relay/internal/ioprio"
	"version-relay/internal/pkgview"
	"version-relay/internal/upload"
)

func cmdPkgCheck(args []string) int {
	fset := flag.NewFlagSet("pkgcheck", flag.ContinueOnError)
	cfgPath := fset.String("config", "", "配置文件路径（默认: exe 同目录 version-relay.yaml）")
	last := fset.Int("last", 20, "检查最近修改的 N 个包")
	all := fset.Bool("all", false, "检查全部包")
	if err := fset.Parse(args); err != nil {
		return 2
	}
	path := *cfgPath
	if path == "" {
		p, err := defaultConfigPath()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 2
		}
		path = p
	}
	cfg, err := config.Load(path, *cfgPath != "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置加载失败: %v\n", err)
		return 2
	}
	pkgs, broken, err := newestPackages(cfg.Storage.Root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读不了存储根目录")
		return 2
	}
	total := len(pkgs)
	if !*all && *last >= 0 && total > *last {
		pkgs = pkgs[:*last]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	removeStaleCheckDirs(cfg.Storage.DataDir)
	bad := 0
	fmt.Printf("包内浏览体检：共 %d 个包，检查最近的 %d 个。只读，不改任何包；不输出包名和文件名。\n", total, len(pkgs))
	ioprio.Background("pkgcheck", func() { bad, err = checkPackages(ctx, os.Stdout, cfg, pkgs) })
	if broken > 0 {
		fmt.Printf("另有 %d 个文件扩展名是压缩包但打不开，没有检查。\n", broken)
	}
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "体检中断：%v\n", err)
		return 2
	case bad > 0:
		fmt.Printf("结论：%d 个包有问题，见上面标“有问题”的行。\n", bad)
		return 1
	}
	fmt.Println("结论：没有问题。")
	return 0
}

type pkgFile struct {
	path string
	size int64
	mod  time.Time
}

// newestPackages lists the packages under root, newest first, and counts
// the files that look like one but do not open.
func newestPackages(root string) (out []pkgFile, broken int, err error) {
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			return nil
		}
		if p != root && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !pkgview.IsArchiveCandidate(d.Name()) {
			return nil
		}
		fi, err := d.Info()
		if err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		if pkgview.IsZipFile(p) {
			out = append(out, pkgFile{p, fi.Size(), fi.ModTime()})
		} else if !strings.EqualFold(filepath.Ext(p), ".exe") { // mostly ordinary programs
			broken++
		}
		return nil
	})
	slices.SortFunc(out, func(a, b pkgFile) int { return b.mod.Compare(a.mod) })
	return out, broken, err
}

const checkDirPrefix = "pkgcheck-"

// removeStaleCheckDirs deletes what a check that was killed left behind.
func removeStaleCheckDirs(dataDir string) {
	dirs, _ := filepath.Glob(filepath.Join(dataDir, checkDirPrefix+"*"))
	for _, d := range dirs {
		if fi, err := os.Lstat(d); err == nil && fi.IsDir() && time.Since(fi.ModTime()) > 24*time.Hour {
			_ = os.RemoveAll(d)
		}
	}
}

func checkPackages(ctx context.Context, w io.Writer, cfg *config.Config, pkgs []pkgFile) (bad int, err error) {
	// Not the directory of the running service, which empties its own.
	tmp, err := os.MkdirTemp(cfg.Storage.DataDir, checkDirPrefix)
	if err != nil {
		return 0, errors.New("数据目录里建不了临时目录")
	}
	defer os.RemoveAll(tmp)
	m, err := pkgview.NewManager("", pkgview.Options{
		TempDir:        tmp,
		MaxNested:      uint64(cfg.PkgView.MaxNestedMB) << 20,
		ProcessTimeout: time.Duration(cfg.PkgView.ProcessTimeoutSeconds) * time.Second,
		DiskOK: func(need int64) error {
			free, err := upload.FreeSpace(tmp)
			if err != nil || int64(free) < need+(2<<30) {
				return errors.New("磁盘空间不够")
			}
			return nil
		},
	})
	if err != nil {
		return 0, errors.New("数据目录里建不了临时目录")
	}
	defer m.Close()
	for i, p := range pkgs {
		start := time.Now()
		r, err := m.Check(ctx, p.path)
		if ctx.Err() != nil {
			return bad, errors.New("已取消")
		}
		mark := "正常"
		if err != nil || !r.OK() {
			mark = "有问题"
			bad++
		}
		fmt.Fprintf(w, "\n%d. %s，%.1f MB，用时 %.1f 秒\n", i+1, mark, float64(p.size)/(1<<20), time.Since(start).Seconds())
		if err != nil {
			fmt.Fprintf(w, "   读不了：%s\n", m.Explain(err))
			continue
		}
		fmt.Fprintf(w, "   列出 %d 个文件，包里有 %d 个", r.Listed, r.Actual)
		if r.LibJars > 0 {
			fmt.Fprintf(w, "；其中 lib 里的 jar %d 个", r.LibJars)
		}
		fmt.Fprintf(w, "\n   试取 %d 个文件，失败 %d 个\n", r.Tried, r.Failed)
		if r.NamesGBK > 0 {
			fmt.Fprintf(w, "   按中文编码（GBK）读出的名字 %d 个\n", r.NamesGBK)
		}
		if r.NamesBad > 0 {
			fmt.Fprintf(w, "   有认不出的字符的名字 %d 个\n", r.NamesBad)
		}
		if r.SameName > 0 {
			fmt.Fprintf(w, "   包里有 %d 个重名文件，点开的是第一个\n", r.SameName)
		}
		for _, m := range []map[string]int{r.NotExpanded, r.Notes} {
			for _, reason := range sortedKeys(m) {
				fmt.Fprintf(w, "   %d 处：%s\n", m[reason], reason)
			}
		}
	}
	fmt.Fprintln(w)
	return bad, nil
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
