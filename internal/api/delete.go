package api

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/ButterFuture/GoQuark/internal/client"
)

const (
	fileDeletePath = "/1/clouddrive/file/delete"
	fileTaskPath   = "/1/clouddrive/task"

	// actionTypeRecycle moves entries to the recycle bin (restorable from the
	// Quark client), which is what the web client's 删除 does.
	actionTypeRecycle = 1
)

// LookupTarget resolves a remote path ("/a/b.txt") or a bare fid into a drive
// entry. Bare fids have no name lookup endpoint, so the fid doubles as the name.
func LookupTarget(c *client.Client, target string) (*FileEntry, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, errors.New("empty target")
	}
	if !strings.Contains(target, "/") {
		if target == "0" {
			return nil, errors.New("refusing to delete the drive root")
		}
		return &FileEntry{FID: target, Name: target}, nil
	}
	clean := path.Clean(cleanPath(target))
	if clean == "/" {
		return nil, errors.New("refusing to delete the drive root")
	}
	fid, isDir, err := ResolvePath(c, clean)
	if err != nil {
		return nil, err
	}
	e := &FileEntry{FID: fid, Dir: isDir, Name: path.Base(clean), Path: clean}
	// The path walk does not carry size/display name, and the drive may have
	// renamed the entry, so take it from the parent listing when possible.
	if parentFID, parentIsDir, err := ResolvePath(c, path.Dir(clean)); err == nil && parentIsDir {
		if list, err := ListDir(c, parentFID, 1, 200); err == nil {
			for _, it := range list {
				if it.FID == fid {
					e.Name, e.Size, e.Dir = it.Name, it.Size, it.Dir
					break
				}
			}
		}
	}
	return e, nil
}

// DeleteFiles moves fids to the recycle bin and returns the async task id.
// Quark performs the removal server-side; call WaitTask to confirm it landed.
func DeleteFiles(c *client.Client, fids []string) (string, error) {
	if len(fids) == 0 {
		return "", errors.New("no files given")
	}
	if DemoMode {
		return "", errors.New("demo mode: delete is disabled (screenshot build)")
	}
	resp, err := c.DoJSON("POST", client.DriveDomain+fileDeletePath, nil, map[string]any{
		"action_type":  actionTypeRecycle,
		"filelist":     fids,
		"exclude_fids": []string{},
	})
	if err != nil {
		return "", err
	}
	if ae := authFromBody(resp); ae != nil {
		return "", ae
	}
	return deleteTaskID(resp)
}

// deleteTaskID pulls data.task_id out of a delete response.
func deleteTaskID(resp map[string]any) (string, error) {
	if resp == nil {
		return "", errors.New("delete: empty response")
	}
	if code, ok := asInt(resp["code"]); ok && code != 0 && code != 200 {
		return "", fmt.Errorf("delete: code=%v message=%v", resp["code"], resp["message"])
	}
	data, _ := resp["data"].(map[string]any)
	if data == nil {
		return "", fmt.Errorf("delete: no data (message=%v)", resp["message"])
	}
	id := str(data["task_id"])
	if id == "" {
		return "", errors.New("delete: response has no task_id")
	}
	return id, nil
}

// WaitTask polls a drive-side async task (delete, move, copy) until it ends.
// The returned state is for reporting; only wait errors mean "not confirmed".
func WaitTask(c *client.Client, taskID string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		q := url.Values{}
		q.Set("task_id", taskID)
		q.Set("retry_index", "0")
		resp, err := c.DoJSON("GET", client.DriveDomain+fileTaskPath, q, nil)
		if err != nil {
			return "", err
		}
		done, state, err := taskState(resp)
		if done {
			return state, err
		}
		if time.Now().After(deadline) {
			return state, fmt.Errorf("task %s still %s after %s", taskID, state, timeout.Round(time.Second))
		}
		time.Sleep(400 * time.Millisecond)
	}
}

// taskState maps a /task payload to (finished, human state, error).
// Quark reports data.status: 2 = success, 3/4 = failed, anything else = running.
func taskState(resp map[string]any) (done bool, state string, err error) {
	data, _ := resp["data"].(map[string]any)
	if data == nil {
		return false, "unknown", errors.New("task: response has no data")
	}
	status, ok := asInt(data["status"])
	if !ok {
		return false, "pending", nil
	}
	switch status {
	case 2:
		return true, "done", nil
	case 3, 4:
		msg := str(data["message"])
		if msg == "" {
			msg = fmt.Sprintf("status=%d", status)
		}
		return true, "failed", fmt.Errorf("task failed: %s", msg)
	default:
		return false, fmt.Sprintf("status=%d", status), nil
	}
}
