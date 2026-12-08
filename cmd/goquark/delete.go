package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ButterFuture/GoQuark/internal/api"
	"github.com/ButterFuture/GoQuark/internal/client"
	"github.com/ButterFuture/GoQuark/internal/output"
	"github.com/charmbracelet/x/term"
)

// cmdDelete moves remote files or folders to the recycle bin.
//
//	goquark delete /docs/a.zip
//	goquark delete /a.zip /b.zip --yes
//
// Deletion is destructive, so an interactive run asks once for the whole batch
// and a non-interactive one (pipe, agent) refuses without --yes.
func cmdDelete(args []string) {
	cfg, rest, jsonFlag := loadCfg(args)
	// Flags may come before or after the targets, so scan instead of using
	// flag.Parse (which stops at the first positional argument).
	yes := false
	targets := make([]string, 0, len(rest))
	for _, a := range rest {
		switch a {
		case "--yes", "-y", "-f", "--force":
			yes = true
		default:
			targets = append(targets, a)
		}
	}
	if len(targets) == 0 {
		fatal(errors.New("usage: goquark delete <remote-path|fid>... [--yes] [--json]"))
	}
	if err := cfg.RequireLogin(); err != nil {
		fatal(err)
	}
	c := client.New(cfg)

	var entries []*api.FileEntry
	failed := make([]map[string]string, 0)
	for _, t := range targets {
		e, err := api.LookupTarget(c, t)
		if err != nil {
			failed = append(failed, map[string]string{"target": t, "error": err.Error()})
			continue
		}
		entries = append(entries, e)
	}
	if len(entries) == 0 {
		for _, f := range failed {
			fmt.Fprintf(os.Stderr, "%s: %s\n", f["target"], f["error"])
		}
		fatal(errors.New("nothing to delete"))
	}

	if !yes {
		if !stdinIsTerminal() {
			for _, f := range failed {
				fmt.Fprintf(os.Stderr, "%s: %s\n", f["target"], f["error"])
			}
			fatal(errors.New("refusing to delete without confirmation in a non-interactive session; pass --yes"))
		}
		fmt.Printf("将删除 %d 项（移入回收站，可在夸克客户端恢复）:\n", len(entries))
		for _, e := range entries {
			kind, size := "文件", uploadSize(e.Size)
			if e.Dir {
				kind, size = "目录", "-"
			}
			fmt.Printf("  %s  %-10s  %s\n", kind, size, displayName(e))
		}
		fmt.Print("确认？[y/N] ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if s := strings.ToLower(strings.TrimSpace(line)); s != "y" && s != "yes" {
			fmt.Println("已取消")
			return
		}
	}

	fids := make([]string, 0, len(entries))
	for _, e := range entries {
		fids = append(fids, e.FID)
	}
	taskID, err := api.DeleteFiles(c, fids)
	if err != nil {
		fatal(err)
	}
	state, waitErr := api.WaitTask(c, taskID, 15*time.Second)

	deleted := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		deleted = append(deleted, map[string]any{
			"fid":  e.FID,
			"path": e.Path,
			"name": e.Name,
			"dir":  e.Dir,
			"size": e.Size,
		})
	}
	if output.WantJSON(jsonFlag) {
		out := map[string]any{
			"success": true,
			"task_id": taskID,
			"state":   state,
			"deleted": deleted,
			"count":   len(deleted),
			"recycle": true,
			"failed":  failed,
		}
		if waitErr != nil {
			out["confirmed"] = false
			out["wait_error"] = waitErr.Error()
		} else {
			out["confirmed"] = state == "done"
		}
		if err := output.PrintJSON(os.Stdout, out); err != nil {
			fatal(err)
		}
		return
	}

	for _, f := range failed {
		fmt.Fprintf(os.Stderr, "跳过 %s: %s\n", f["target"], f["error"])
	}
	if waitErr != nil {
		fmt.Printf("已提交删除 %d 项（task %s），服务端尚未确认：%v\n", len(entries), taskID, waitErr)
		fmt.Println("可在 goquark ls 复查；文件已在回收站，可用夸克客户端恢复")
		return
	}
	fmt.Printf("已删除 %d 项（task %s，回收站可恢复）\n", len(entries), taskID)
}

// displayName prefers the path the user typed, falling back to the entry name.
func displayName(e *api.FileEntry) string {
	if e.Path != "" {
		return e.Path
	}
	if e.Name != "" {
		return e.Name
	}
	return e.FID
}

// stdinIsTerminal reports whether stdin is an interactive terminal, so the
// confirmation prompt never reads from a pipe or /dev/null.
func stdinIsTerminal() bool {
	return term.IsTerminal(os.Stdin.Fd())
}
