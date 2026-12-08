package api

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"testing"
)

// The server checks a part's X-Oss-Hash-Ctx against the bytes of all earlier
// parts, so the snapshot must expose the raw SHA-1 state, not a digest.
func TestSha1CtxSnapshotsPrefixState(t *testing.T) {
	h := sha1.New()
	// One full 64-byte block, so the state is genuinely advanced. The five
	// words below were computed with an independent SHA-1 implementation.
	if _, err := h.Write(bytes.Repeat([]byte("a"), 64)); err != nil {
		t.Fatal(err)
	}
	ctx, err := sha1Ctx(h)
	if err != nil {
		t.Fatalf("sha1Ctx: %v", err)
	}
	want := ossHashCtx{
		HashType: "sha1",
		H0:       "3662244075",
		H1:       "775388191",
		H2:       "2286849874",
		H3:       "2203208683",
		H4:       "3880697277",
		Nl:       "512",
		Nh:       "0",
		Data:     "",
		Num:      "0",
	}
	if *ctx != want {
		t.Fatalf("sha1Ctx = %+v, want %+v", *ctx, want)
	}

	// Pending bytes live in the marshaled block; the emitted length includes
	// them, which is what the server compares.
	if _, err := h.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	next, err := sha1Ctx(h)
	if err != nil {
		t.Fatalf("sha1Ctx: %v", err)
	}
	if next.H0 != ctx.H0 {
		t.Fatalf("H0 changed without a second full block: %+v", next)
	}
	if next.Nl != "536" {
		t.Fatalf("Nl = %s, want 536", next.Nl)
	}
}

func TestSha1CtxJSONShape(t *testing.T) {
	ctx, err := sha1Ctx(sha1.New())
	if err != nil {
		t.Fatalf("sha1Ctx: %v", err)
	}
	raw, err := json.Marshal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"hash_type", "h0", "h1", "h2", "h3", "h4", "Nl", "Nh", "data", "num"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("missing key %q in %s", k, raw)
		}
	}
}

func TestMimeTypeFallback(t *testing.T) {
	if got := mimeType("data.unknown-ext"); got != "application/octet-stream" {
		t.Fatalf("mimeType = %q", got)
	}
	if got := mimeType("clip.mp4"); got != "video/mp4" {
		t.Fatalf("mimeType(clip.mp4) = %q", got)
	}
}
