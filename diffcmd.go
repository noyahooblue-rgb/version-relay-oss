package main

// rc5 §12.4 command-line tools for the diff database <data_dir>/vr.db:
//
//   export-legacy  write vr.db back to diff/state.json (pre-rc5 format)
//                  so an older exe can be put back by 回退.bat. Writes
//                  only inside <data_dir>/diff.
//   diff-fsck      read-only consistency check of vr.db against the
//                  snapshot/report files; exit 1 when it finds problems.
//
// Both are meant to run with the service stopped.

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"version-relay/internal/config"
	"version-relay/internal/diffstore"
)

func diffDirFromFlags(name string, args []string) (string, int) {
	fset := flag.NewFlagSet(name, flag.ContinueOnError)
	cfgPath := fset.String("config", "", "配置文件路径（默认: exe 同目录 version-relay.yaml）")
	if err := fset.Parse(args); err != nil {
		return "", 2
	}
	explicit := *cfgPath != ""
	path := *cfgPath
	if path == "" {
		p, err := defaultConfigPath()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return "", 1
		}
		path = p
	}
	cfg, err := config.Load(path, explicit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置加载失败: %v\n", err)
		return "", 1
	}
	return filepath.Join(cfg.Storage.DataDir, "diff"), 0
}

func cmdExportLegacy(args []string) int {
	dir, code := diffDirFromFlags("export-legacy", args)
	if code != 0 {
		return code
	}
	res, err := diffstore.ExportLegacy(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "导出失败: %v\n", err)
		return 1
	}
	fmt.Printf("已导出旧版比对数据 %s：快照 %d、卡片 %d、报告文件 %d 个；%d 个压缩文件已转回旧版能读的 gzip\n",
		filepath.Join(dir, "state.json"), res.Snapshots, res.Cards, res.Reports, res.Converted)
	return 0
}

func cmdDiffFsck(args []string) int {
	dir, code := diffDirFromFlags("diff-fsck", args)
	if code != 0 {
		return code
	}
	probs, err := diffstore.Fsck(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "检查失败: %v\n", err)
		return 2
	}
	if len(probs) == 0 {
		fmt.Println("diff-fsck: 比对数据一致，未发现问题")
		return 0
	}
	for _, p := range probs {
		fmt.Println("diff-fsck: " + p)
	}
	fmt.Printf("diff-fsck: 发现 %d 个问题\n", len(probs))
	return 1
}
