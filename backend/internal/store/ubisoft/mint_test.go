package ubisoft

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// recorder is a batch minter that notes the size and contents of every call.
type recorder struct {
	calls [][]string
	urls  func(path string) []string
	fail  func(call int, paths []string) error
}

func (r *recorder) mint(_ context.Context, paths []string) ([][]string, error) {
	r.calls = append(r.calls, paths)
	if r.fail != nil {
		if err := r.fail(len(r.calls), paths); err != nil {
			return nil, err
		}
	}
	out := make([][]string, len(paths))
	for i, p := range paths {
		if r.urls != nil {
			out[i] = r.urls(p)
			continue
		}
		out[i] = []string{"https://cdn/" + p}
	}
	return out, nil
}

// TestMintSliceUrlsBatchesPositionally is the shape guard. The socket serialises, so batching is
// what turned 1854 round trips into 18 — and a batch that mapped every path to the first reply
// would download one slice hundreds of times while hashing failures hid the cause.
func TestMintSliceUrlsBatchesPositionally(t *testing.T) {
	paths := make([]string, 250)
	for i := range paths {
		paths[i] = fmt.Sprintf("slices_v3/0/%04X", i)
	}
	rec := &recorder{}
	got, err := mintSliceUrls(context.Background(), rec.mint, paths, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.calls) != 3 || len(rec.calls[0]) != 100 || len(rec.calls[1]) != 100 || len(rec.calls[2]) != 50 {
		t.Fatalf("batches = %v, want 100/100/50", []int{len(rec.calls[0]), len(rec.calls[1]), len(rec.calls[2])})
	}
	if len(got) != 250 {
		t.Fatalf("minted %d paths, want 250", len(got))
	}
	for _, p := range paths {
		if got[p][0] != "https://cdn/"+p {
			t.Fatalf("path %s got %v: positional mapping is wrong", p, got[p])
		}
	}
}

// TestMintSliceUrlsReopensOnStall is the recovery the 42-minute loss demanded: a service that
// stops answering must cost one re-minted batch, not the acquisition.
func TestMintSliceUrlsReopensOnStall(t *testing.T) {
	paths := make([]string, 150)
	for i := range paths {
		paths[i] = fmt.Sprintf("slices_v3/0/%04X", i)
	}
	rec := &recorder{fail: func(call int, _ []string) error {
		if call == 1 {
			return fmt.Errorf("ubisoft: demux service request 1810 timed out: %w", ErrDemuxStalled)
		}
		return nil
	}}
	reopens := 0
	fresh := &recorder{}
	got, err := mintSliceUrls(context.Background(), rec.mint, paths, 100,
		func(context.Context) (batchMinter, error) {
			reopens++
			return fresh.mint, nil
		})
	if err != nil {
		t.Fatalf("a stall must be recovered, not fatal: %v", err)
	}
	if reopens != 1 {
		t.Fatalf("reopens = %d, want exactly one", reopens)
	}
	if len(got) != 150 {
		t.Fatalf("minted %d, want all 150 after recovery", len(got))
	}
	// The stalled batch is asked again in full, and every later batch goes to the new connection
	// rather than back to the one that stopped answering.
	if len(fresh.calls) != 2 || len(fresh.calls[0]) != 100 || len(fresh.calls[1]) != 50 {
		t.Fatalf("re-opened batches = %d/%d, want the stalled 100 then the remaining 50",
			len(fresh.calls[0]), len(fresh.calls[1]))
	}
	for i, p := range fresh.calls[0] {
		if p != paths[i] {
			t.Fatalf("re-minted batch starts at %q, want the stalled batch from %q", p, paths[0])
		}
	}
	if len(rec.calls) != 1 {
		t.Fatalf("the stalled connection got %d calls, want only the batch it was asked before failing",
			len(rec.calls))
	}
}

// TestMintSliceUrlsDoesNotReopenOnRefusal keeps a wrong request from being retried forever: only
// a stall means the channel is dead.
func TestMintSliceUrlsDoesNotReopenOnRefusal(t *testing.T) {
	refused := errors.New("ubisoft: download service refused initialisation")
	rec := &recorder{fail: func(_ int, _ []string) error { return refused }}
	reopened := false
	_, err := mintSliceUrls(context.Background(), rec.mint, []string{"a", "b"}, 100,
		func(context.Context) (batchMinter, error) {
			reopened = true
			return (&recorder{}).mint, nil
		})
	if err == nil {
		t.Fatal("a refusal must surface")
	}
	if reopened {
		t.Error("a refused request re-opened the connection; only a stall should")
	}
	if !strings.Contains(err.Error(), "refused initialisation") {
		t.Errorf("error %q lost the cause", err)
	}
}

// TestMintSliceUrlsToleratesAMissingPath: one path the service will not mint must not cost the
// other ninety-nine in its batch. Those slices fall back to the candidate walk individually.
func TestMintSliceUrlsToleratesAMissingPath(t *testing.T) {
	rec := &recorder{urls: func(p string) []string {
		if p == "bad" {
			return nil
		}
		return []string{"https://cdn/" + p}
	}}
	got, err := mintSliceUrls(context.Background(), rec.mint, []string{"a", "bad", "c"}, 100, nil)
	if err != nil {
		t.Fatalf("a missing path must not fail the batch: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("minted %d, want the two that answered: %v", len(got), got)
	}
	if _, ok := got["bad"]; ok {
		t.Error("the unanswered path was recorded as minted")
	}
}

// TestStreamSliceUsesTheBatchedUrlWithoutTheSocket proves the transfer path is off the demux
// channel: session is nil here, so any mint during a slice fetch would panic rather than fail
// quietly. That is the difference between 18 socket requests per title and 1854.
func TestStreamSliceUsesTheBatchedUrlWithoutTheSocket(t *testing.T) {
	payload := []byte("slice served from a batch-minted url")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(payload)
	}))
	defer srv.Close()

	f, err := os.CreateTemp(t.TempDir(), "slice")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(int64(len(payload))); err != nil {
		t.Fatal(err)
	}
	c := &Client{}
	sl := PlanSlice{CDNPath: "slices_v3/0/ABC", Size: uint64(len(payload)), VerifySha1: ubiSha1Hex(payload)}
	n, err := c.streamSlice(context.Background(), nil, sl, f, []string{srv.URL + "/x"})
	if err != nil {
		t.Fatalf("the batched URL should have served it without touching the socket: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("placed %d bytes, want %d", n, len(payload))
	}
	got := make([]byte, len(payload))
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("content = %q", got)
	}
}
