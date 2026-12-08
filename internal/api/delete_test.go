package api

import (
	"strings"
	"testing"
)

func TestDeleteTaskID(t *testing.T) {
	cases := []struct {
		name string
		resp map[string]any
		want string
		err  string
	}{
		{
			name: "task id under data",
			resp: map[string]any{"code": float64(0), "data": map[string]any{"task_id": "abc123"}},
			want: "abc123",
		},
		{
			name: "business error code",
			resp: map[string]any{"code": float64(23018), "message": "空间不足"},
			err:  "空间不足",
		},
		{
			name: "missing task id",
			resp: map[string]any{"code": float64(0), "data": map[string]any{}},
			err:  "no task_id",
		},
	}
	for _, c := range cases {
		got, err := deleteTaskID(c.resp)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("%s: want error containing %q, got %v", c.name, c.err, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: unexpected error %v", c.name, err)
		}
		if got != c.want {
			t.Fatalf("%s: want %q, got %q", c.name, c.want, got)
		}
	}
}

func TestTaskState(t *testing.T) {
	if done, state, err := taskState(map[string]any{
		"data": map[string]any{"status": float64(2)},
	}); !done || state != "done" || err != nil {
		t.Fatalf("status 2 should be done: done=%v state=%s err=%v", done, state, err)
	}
	if done, _, _ := taskState(map[string]any{
		"data": map[string]any{"status": float64(1)},
	}); done {
		t.Fatal("status 1 should still be pending")
	}
	if done, state, err := taskState(map[string]any{
		"data": map[string]any{"status": float64(3), "message": "删除失败"},
	}); !done || state != "failed" || err == nil {
		t.Fatalf("status 3 should fail: done=%v state=%s err=%v", done, state, err)
	}
	if done, _, err := taskState(map[string]any{}); done || err == nil {
		t.Fatal("empty payload should be pending with an error")
	}
}
