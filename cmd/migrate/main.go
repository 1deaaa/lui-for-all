// Command migrate 把 Python 版导出的 JSON 数据回灌到 Go 版 WAL。
// 迁移只写入新库，旧 lui.db 保持只读，直到灰度验证完成。
//
// 逐文件硬校验：文件不存在或 JSON 损坏一律明确报错并计入迁移报告，
// 只有显式传入 --allow-missing 才跳过这些文件；任何失败都会让进程非零退出。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/wal"
)

func main() {
	from := flag.String("from", "", "Python 版导出目录（含 projects.json 等）")
	walPath := flag.String("wal", "workspace/lui-go.wal", "目标 WAL 路径")
	allowMissing := flag.Bool("allow-missing", false, "显式允许缺失或损坏的 JSON 文件被跳过并计入汇总")
	flag.Parse()
	if *from == "" {
		fmt.Fprintln(os.Stderr, "必须指定 --from")
		os.Exit(1)
	}

	report, err := runWithOptions(*from, *walPath, *allowMissing)
	if printErr := report.Print(os.Stdout); printErr != nil {
		fmt.Fprintln(os.Stderr, "输出迁移报告失败:", printErr)
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "迁移失败:", err)
		os.Exit(1)
	}
	if report.HasFailures() {
		fmt.Fprintln(os.Stderr, "迁移报告含失败实体")
		os.Exit(1)
	}
}

// run 以严格模式执行迁移：任一文件缺失或损坏都会返回错误。
func run(from, walPath string) error {
	report, err := runWithOptions(from, walPath, false)
	if printErr := report.Print(os.Stdout); printErr != nil {
		if err != nil {
			return err
		}
		return printErr
	}
	return err
}

// runWithOptions 打开目标 WAL，按完整实体清单逐文件校验并写入，
// 返回逐实体报告与汇总错误。allowMissing 只影响缺失/损坏文件的处理，
// 不掩盖写入 WAL 阶段的任何错误。
func runWithOptions(from, walPath string, allowMissing bool) (migrationReport, error) {
	started := time.Now()
	report := migrationReport{Entities: make([]entityReport, 0, len(entitySpecs))}

	engine, err := wal.Open(walPath)
	if err != nil {
		report.Duration = time.Since(started)
		return report, fmt.Errorf("打开 WAL %q 失败: %w", walPath, err)
	}
	defer func() {
		if closeErr := engine.Close(); closeErr != nil {
			fmt.Fprintln(os.Stderr, "关闭 WAL 失败:", closeErr)
		}
	}()

	f := store.New(engine)
	ctx := context.Background()
	now := clock.Real{}.Now()
	failures := 0

	for _, spec := range entitySpecs {
		path := entityPath(from, spec.Name)
		raw, loadErr := loadEntityFile(path)
		if loadErr != nil {
			if allowMissing {
				report.Entities = append(report.Entities, entityReport{
					Name: spec.Name, Skipped: 1, Err: loadErr.Error(),
				})
				continue
			}
			report.Entities = append(report.Entities, entityReport{
				Name: spec.Name, Failed: 1, Err: loadErr.Error(),
			})
			failures++
			continue
		}

		count, applyErr := spec.Apply(ctx, f, now, raw)
		if applyErr != nil {
			report.Entities = append(report.Entities, entityReport{
				Name: spec.Name, Success: count, Failed: 1, Err: applyErr.Error(),
			})
			failures++
			continue
		}
		report.Entities = append(report.Entities, entityReport{Name: spec.Name, Success: count})
	}

	report.Duration = time.Since(started)
	if failures > 0 {
		return report, fmt.Errorf("共 %d 类实体迁移失败，详见迁移报告", failures)
	}
	return report, nil
}
