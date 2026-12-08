package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ButterFuture/GoQuark/internal/api"
	"github.com/ButterFuture/GoQuark/internal/client"
	"github.com/ButterFuture/GoQuark/internal/output"
)

// cmdUpload streams a local file into the drive as one multipart upload.
// The remote path behaves like a copy destination: a trailing "/" or an
// existing directory keeps the local name, anything else is the full remote
// path whose parent is created when missing (default "/").
func cmdUpload(args []string) {
	cfg, rest, jsonFlag := loadCfg(args)
	if err := cfg.RequireLogin(); err != nil {
		fatal(err)
	}

	opts := api.UploadOptions{}
	var pos []string
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "--overwrite" || a == "-f":
			opts.Overwrite = true
		case a == "--concurrency" || a == "-c":
			if i+1 >= len(rest) {
				fatal(fmt.Errorf("--concurrency needs a value"))
			}
			opts.Concurrency = parseConcurrency(rest[i+1])
			i++
		case strings.HasPrefix(a, "--concurrency="):
			opts.Concurrency = parseConcurrency(strings.TrimPrefix(a, "--concurrency="))
		case strings.HasPrefix(a, "-") && a != "-":
			fatal(fmt.Errorf("upload: unknown flag %s", a))
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) < 1 || len(pos) > 2 {
		fatal(fmt.Errorf("usage: goquark upload <local-file> [remote-dir|remote-path] [--overwrite] [--concurrency N]"))
	}
	local := expandHome(pos[0])
	remote := "/"
	if len(pos) == 2 {
		remote = pos[1]
	}

	info, err := os.Stat(local)
	if err != nil {
		fatal(err)
	}
	if info.IsDir() {
		fatal(fmt.Errorf("%s is a directory; only single files can be uploaded", local))
	}

	wantJSON := output.WantJSON(jsonFlag)
	var bar *uploadBar
	if !wantJSON {
		fmt.Fprintf(os.Stderr, "上传 %s (%s) → %s\n", filepath.Base(local), uploadSize(info.Size()), remote)
		bar = newUploadBar(info.Size())
		opts.OnProgress = bar.update
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res, err := api.UploadFile(ctx, client.New(cfg), local, remote, opts)
	if bar != nil {
		bar.clear()
	}
	if err != nil {
		if ctx.Err() != nil {
			fatal(fmt.Errorf("上传已取消"))
		}
		fatal(err)
	}

	if wantJSON {
		_ = output.PrintJSON(os.Stdout, res)
		return
	}
	mode := ""
	if res.Rapid {
		mode = "（秒传）"
	}
	fmt.Printf("上传完成%s: %s  %s  fid=%s\n", mode, res.Path, uploadSize(res.Size), res.FID)
}

func parseConcurrency(v string) int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 16 {
		fatal(fmt.Errorf("--concurrency must be 1..16"))
	}
	return n
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// uploadBar renders one rewriting progress line on stderr. OnProgress is called
// from several part workers, hence the mutex.
type uploadBar struct {
	total   int64
	start   time.Time
	isTTY   bool
	mu      sync.Mutex
	last    time.Time
	printed bool
}

func newUploadBar(total int64) *uploadBar {
	fi, err := os.Stderr.Stat()
	return &uploadBar{
		total: total,
		start: time.Now(),
		isTTY: err == nil && fi.Mode()&os.ModeCharDevice != 0,
	}
}

func (b *uploadBar) update(done, total int64) {
	if total > 0 {
		b.total = total
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// A pipe gets at most one line per second; a terminal can afford every part.
	if !b.isTTY && b.printed && time.Since(b.last) < time.Second {
		return
	}
	b.last = time.Now()
	b.printed = true

	speed := 0.0
	if elapsed := time.Since(b.start).Seconds(); elapsed > 0 {
		speed = float64(done) / elapsed
	}
	line := fmt.Sprintf("  %5.1f%%  %s/s  %s / %s",
		percent(done, b.total), uploadSize(int64(speed)), uploadSize(done), uploadSize(b.total))
	if remain := b.total - done; remain > 0 && speed > 0 {
		eta := time.Duration(float64(remain) / speed * float64(time.Second))
		line += "  ETA " + eta.Round(time.Second).String()
	}
	if b.isTTY {
		fmt.Fprint(os.Stderr, "\r\033[K"+line)
	} else {
		fmt.Fprintln(os.Stderr, line)
	}
}

func (b *uploadBar) clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.isTTY {
		fmt.Fprint(os.Stderr, "\r\033[K")
	}
}

func percent(done, total int64) float64 {
	if total <= 0 {
		return 100
	}
	return float64(done) * 100 / float64(total)
}

func uploadSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	f := float64(n)
	for _, u := range []string{"KiB", "MiB", "GiB", "TiB"} {
		f /= 1024
		if f < 1024 {
			return fmt.Sprintf("%.1f %s", f, u)
		}
	}
	return fmt.Sprintf("%.1f PiB", f/1024)
}
