package ubisoft

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func ubiSha1Hex(b []byte) string {
	s := sha1.Sum(b)
	return strings.ToUpper(hex.EncodeToString(s[:]))
}

func zstdBytes(t *testing.T, payload []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := zstd.NewWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// rejectedByZlib reports whether a body fails zlib framing, which is what makes the
// raw-deflate fallback reachable rather than theoretical.
func rejectedByZlib(b []byte) bool {
	r, err := zlib.NewReader(bytes.NewReader(b))
	if err != nil {
		return true
	}
	r.Close()
	return false
}

// staticFetcher plays the role of the CDN for the assembly tests: it writes the bytes it maps
// for a slice straight into the file at the slice's offset, exactly as the streaming fetcher
// does, without needing a live download session.
func staticFetcher(bodies map[string][]byte) sliceFetcher {
	return func(_ context.Context, sl PlanSlice, f *os.File) (int64, error) {
		b, ok := bodies[sl.CDNPath]
		if !ok {
			return 0, fmt.Errorf("no body for %s", sl.CDNPath)
		}
		n, err := f.WriteAt(b, int64(sl.Offset))
		return int64(n), err
	}
}

func staged(t *testing.T, dir, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".ubi-") {
			out = append(out, e.Name())
		}
	}
	return out
}

// TestWriteUbisoftFilePlacesSlicesAtTheirOffsets pins the reason the file is pre-sized: a
// patched build delivers slices out of order, and an assembly that appends as it goes writes
// the file in arrival order and produces a silently wrong game.
func TestWriteUbisoftFilePlacesSlicesAtTheirOffsets(t *testing.T) {
	dir := t.TempDir()
	head := []byte("AAAA")
	tail := []byte("BBBB")
	pf := PlanFile{Path: "data_win32/sound.dat", Size: 12, Slices: []PlanSlice{
		{CDNPath: "slices_v3/0/TAIL", Offset: 8, Size: 4},
		{CDNPath: "slices_v3/0/HEAD", Offset: 0, Size: 4},
	}}
	fetch := staticFetcher(map[string][]byte{"slices_v3/0/HEAD": head, "slices_v3/0/TAIL": tail})

	if err := writeUbisoftFile(context.Background(), dir, pf, fetch, nil); err != nil {
		t.Fatal(err)
	}
	got := staged(t, dir, "data_win32/sound.dat")
	want := []byte("AAAA\x00\x00\x00\x00BBBB")
	if len(got) != 12 {
		t.Fatalf("file is %d bytes, want the declared 12 (holes kept by pre-sizing): %q", len(got), got)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("content = %q, want AAAA at 0 and BBBB at 8", got)
	}
	if l := leftovers(t, dir); len(l) != 0 {
		t.Fatalf("temp files left behind: %v", l)
	}
}

func TestWriteUbisoftFileWritesAnEmptyManifestFile(t *testing.T) {
	dir := t.TempDir()
	pf := PlanFile{Path: "data_win32/dump.txt", Size: 0}
	if err := writeUbisoftFile(context.Background(), dir, pf, staticFetcher(nil), nil); err != nil {
		t.Fatal(err)
	}
	if got := staged(t, dir, "data_win32/dump.txt"); len(got) != 0 {
		t.Fatalf("content = %q, want an empty file that exists", got)
	}
}

// TestWriteUbisoftFileReportsProgressPerSlice is the visibility fix. The old loop wrote each
// file only once all of its slices were in RAM, so a 285 MB .dat showed as a flat bar for
// minutes and an operator could not tell a download from a hang.
func TestWriteUbisoftFileReportsProgressPerSlice(t *testing.T) {
	dir := t.TempDir()
	bodies := map[string][]byte{"a": []byte("AAAA"), "b": []byte("BBBB"), "c": []byte("CC")}
	pf := PlanFile{Path: "game.bin", Size: 10, Slices: []PlanSlice{
		{CDNPath: "a", Offset: 0, Size: 4},
		{CDNPath: "b", Offset: 4, Size: 4},
		{CDNPath: "c", Offset: 8, Size: 2},
	}}
	var calls []int64
	report := func(n int64) { calls = append(calls, n) }

	if err := writeUbisoftFile(context.Background(), dir, pf, staticFetcher(bodies), report); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 {
		t.Fatalf("progress reported %d times (%v), want once per slice", len(calls), calls)
	}
	var sum int64
	for _, n := range calls {
		sum += n
	}
	if sum != 10 {
		t.Fatalf("progress bytes total %d, want the 10 placed", sum)
	}
}

func TestWriteUbisoftFileLeavesNothingOnSliceFailure(t *testing.T) {
	dir := t.TempDir()
	pf := PlanFile{Path: "game/bin.exe", Size: 8, Slices: []PlanSlice{
		{CDNPath: "ok", Offset: 0, Size: 4},
		{CDNPath: "missing", Offset: 4, Size: 4},
	}}
	fetch := staticFetcher(map[string][]byte{"ok": []byte("AAAA")})

	err := writeUbisoftFile(context.Background(), dir, pf, fetch, nil)
	if err == nil {
		t.Fatal("a failing slice must fail the file")
	}
	if !strings.Contains(err.Error(), "game/bin.exe") {
		t.Errorf("error %q does not name the file it failed on", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "game/bin.exe")); !os.IsNotExist(statErr) {
		t.Error("a partial file was renamed into the tree")
	}
	if l := leftovers(t, filepath.Join(dir, "game")); len(l) != 0 {
		t.Errorf("temp files left behind: %v", l)
	}
}

func TestWriteUbisoftFileRejectsASliceThatOverrunsTheFile(t *testing.T) {
	dir := t.TempDir()
	pf := PlanFile{Path: "game.bin", Size: 4, Slices: []PlanSlice{{CDNPath: "a", Offset: 0, Size: 9}}}
	called := false
	fetch := func(_ context.Context, _ PlanSlice, _ *os.File) (int64, error) {
		called = true
		return 0, nil
	}
	if err := writeUbisoftFile(context.Background(), dir, pf, fetch, nil); err == nil {
		t.Fatal("a slice larger than its file must be refused")
	}
	if called {
		t.Error("the overrun must be caught before the bytes are fetched")
	}
}

func TestWriteUbisoftFileRejectsASliceDeliveringTooManyBytes(t *testing.T) {
	dir := t.TempDir()
	pf := PlanFile{Path: "game.bin", Size: 4, Slices: []PlanSlice{{CDNPath: "a", Offset: 0, Size: 4}}}
	fetch := func(_ context.Context, _ PlanSlice, f *os.File) (int64, error) {
		n, err := f.WriteAt([]byte("OVERLONG"), 0)
		return int64(n), err
	}
	if err := writeUbisoftFile(context.Background(), dir, pf, fetch, nil); err == nil {
		t.Fatal("a slice that delivers more than it declared must fail")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "game.bin")); !os.IsNotExist(statErr) {
		t.Error("an overrun file was renamed into the tree")
	}
}

// TestUbisoftAssemblyHoldsOneSliceNotTheWholeFile is the memory guard. Behaviour is identical
// either way — same bytes on disk — so the only way to catch a regression back to buffering is
// to measure the heap at the moment assembly is fullest, from inside the fetcher. The run this
// replaces reached 4.5 GiB RSS on a single title because every decompressed slice was kept.
func TestUbisoftAssemblyHoldsOneSliceNotTheWholeFile(t *testing.T) {
	const fileBytes = 32 << 20
	const sliceBytes = 4 << 20
	dir := t.TempDir()

	pf := PlanFile{Path: "data_win32/big.dat", Size: fileBytes}
	for off := 0; off < fileBytes; off += sliceBytes {
		pf.Slices = append(pf.Slices, PlanSlice{CDNPath: fmt.Sprintf("slices_v3/0/%08X", off),
			Offset: uint64(off), Size: sliceBytes})
	}

	runtime.GC()
	var start runtime.MemStats
	runtime.ReadMemStats(&start)

	var peak uint64
	fetch := func(_ context.Context, sl PlanSlice, f *os.File) (int64, error) {
		body := make([]byte, sl.Size) // one slice, as the streaming fetcher holds
		n, err := f.WriteAt(body, int64(sl.Offset))
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if m.HeapInuse > peak {
			peak = m.HeapInuse
		}
		return int64(n), err
	}
	if err := writeUbisoftFile(context.Background(), dir, pf, fetch, nil); err != nil {
		t.Fatal(err)
	}

	rise := int64(peak) - int64(start.HeapInuse)
	// A buffered assembly rises by the whole file (32 MiB); a streaming one by about one slice.
	if rise > 12<<20 {
		t.Fatalf("heap rose by %d MiB while assembling a %d MiB file; assembly must stream slices "+
			"into the file, never hold the file or the title in memory",
			rise>>20, fileBytes>>20)
	}
}

// TestUbisoftAssemblyStreamsFromTheCDNWithoutBuffering is the end-to-end memory guard. The test
// above only proves the file loop does not hold the file; this one drives the actual fetch, so
// reverting a slice read to io.ReadAll — which is what cost 4.5 GiB of RSS on the live run — is
// caught here rather than on a customer's hardware.
func TestUbisoftAssemblyStreamsFromTheCDNWithoutBuffering(t *testing.T) {
	const sliceBytes = 4 << 20
	payload := bytes.Repeat([]byte{0xAB}, sliceBytes)
	want := ubiSha1Hex(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	pf := PlanFile{Path: "data_win32/common.dat", Size: 4 * sliceBytes}
	for i := 0; i < 4; i++ {
		pf.Slices = append(pf.Slices, PlanSlice{
			CDNPath: fmt.Sprintf("slices_v3/0/%04X", i), Offset: uint64(i) * sliceBytes,
			Size: sliceBytes, VerifySha1: want,
		})
	}

	runtime.GC()
	var start runtime.MemStats
	runtime.ReadMemStats(&start)

	var peak uint64
	fetch := func(ctx context.Context, sl PlanSlice, f *os.File) (int64, error) {
		n, err := streamUbisoftSlice(ctx, srv.Client(), srv.URL+"/"+sl.CDNPath, sl.CDNPath, f, int64(sl.Offset), sl.VerifySha1)
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if m.HeapInuse > peak {
			peak = m.HeapInuse
		}
		return n, err
	}
	if err := writeUbisoftFile(context.Background(), dir, pf, fetch, func(int64) {}); err != nil {
		t.Fatal(err)
	}

	got := staged(t, dir, "data_win32/common.dat")
	if len(got) != len(payload)*4 || !bytes.Equal(got[:sliceBytes], payload) {
		t.Fatalf("assembled %d bytes, want %d of payload", len(got), len(payload)*4)
	}
	rise := int64(peak) - int64(start.HeapInuse)
	if rise > 12<<20 {
		t.Fatalf("heap rose by %d MiB fetching 16 MiB in 4 MiB slices: the fetch buffers instead of "+
			"streaming, which is the defect this replaced", rise>>20)
	}
}

// TestStreamUbisoftSliceHandlesEveryFraming feeds the streaming decoder the same shapes the
// buffered one accepted, because a framing miss now surfaces as a hash mismatch rather than a
// decode error — the bytes still land, they just fail to verify.
func TestStreamUbisoftSliceHandlesEveryFraming(t *testing.T) {
	payload := []byte("Far Cry 3 slice payload, repeated content repeated content repeated")
	cases := map[string][]byte{
		"stored": payload,
		"gzip":   gzipBytes(payload),
		"zlib":   zlibBytes(payload),
		"zstd":   zstdBytes(t, payload),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write(body)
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
			n, err := streamUbisoftSlice(context.Background(), srv.Client(), srv.URL+"/", "cdn/path", f, 0, ubiSha1Hex(payload))
			if err != nil {
				t.Fatalf("streaming a %s slice: %v", name, err)
			}
			if n != int64(len(payload)) {
				t.Fatalf("placed %d bytes, want %d", n, len(payload))
			}
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(payload))
			if _, err := f.ReadAt(got, 0); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("file content = %q", got)
			}
		})
	}
}

// TestStreamUbisoftSliceFallsBackToRawDeflate covers the framing that is easy to dismiss as
// dead: 0x78 is a valid raw-deflate stored block, and zlib rejects it on the check-bits rule,
// so the two framings are only distinguishable by reading the body.
func TestStreamUbisoftSliceFallsBackToRawDeflate(t *testing.T) {
	// BFINAL=0, BTYPE=00 (stored), pad, LEN=5, NLEN=^LEN, the five bytes, then a final empty
	// stored block so the stream is complete. The leading 0x78 is what routes it through the
	// zlib probe that this body is not.
	body := append([]byte{0x78, 0x05, 0x00, 0xFA, 0xFF}, []byte("hello")...)
	body = append(body, 0x01, 0x00, 0x00, 0xFF, 0xFF)
	if !rejectedByZlib(body) {
		t.Fatal("this fixture must be rejected by zlib, that is the case under test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	defer srv.Close()

	f, err := os.CreateTemp(t.TempDir(), "slice")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(5); err != nil {
		t.Fatal(err)
	}
	n, err := streamUbisoftSlice(context.Background(), srv.Client(), srv.URL+"/", "cdn/path", f, 0, ubiSha1Hex([]byte("hello")))
	if err != nil {
		t.Fatalf("raw-deflate fallback: %v", err)
	}
	if n != 5 {
		t.Fatalf("placed %d bytes, want 5", n)
	}
}

// TestStreamUbisoftSliceRejectsATamperedBody is the reason the hash is taken while streaming:
// a CDN that serves the wrong object must not have it written into the release at all.
func TestStreamUbisoftSliceRejectsATamperedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not what the manifest promised"))
	}))
	defer srv.Close()

	f, err := os.CreateTemp(t.TempDir(), "slice")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	_, err = streamUbisoftSlice(context.Background(), srv.Client(), srv.URL+"/", "slices_v3/0/ABC", f, 0, ubiSha1Hex([]byte("promised")))
	if err == nil || !strings.Contains(err.Error(), "content hash mismatch") {
		t.Fatalf("err = %v, want the hash mismatch", err)
	}
	if !strings.Contains(err.Error(), "slices_v3/0/ABC") {
		t.Errorf("error %q should name the slice that failed", err)
	}
}

// TestStreamUbisoftSliceErrorDropsTheToken applies the credential rule to the new fetch path.
// Slice URLs carry the same `_tkn_` grant as the manifest URL, and this is the call that runs
// thousands of times per ingest.
func TestStreamUbisoftSliceErrorDropsTheToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("403 Forbidden"))
	}))
	defer srv.Close()

	f, err := os.CreateTemp(t.TempDir(), "slice")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	signed := srv.URL + "/uplaypc/slices_v3/0/ABCDEF?_tkn_=exp=1797069636~acl=%2Fuplaypc~hmac=d269395692bcb5c44a6c3cd7904c697b"
	_, err = streamUbisoftSlice(context.Background(), srv.Client(), signed, "slices_v3/0/ABCDEF", f, 0, strings.Repeat("0", 40))
	if err == nil {
		t.Fatal("a 403 must be an error")
	}
	for _, secret := range []string{"_tkn_", "hmac", "d269395692bcb5c44a6c3cd7904c697b", "exp=1797069636"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks the signed query (%q): %s", secret, err)
		}
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("error lost the status: %s", err)
	}
}

func TestAcquireOptionsProgressAndFileAreBothWired(t *testing.T) {
	// The provider contract says a caller may leave either callback nil; the assembly must not
	// panic on the way through, which is how the Epic page once showed nothing at all.
	dir := t.TempDir()
	pf := PlanFile{Path: "game.bin", Size: 4, Slices: []PlanSlice{{CDNPath: "a", Offset: 0, Size: 4}}}
	if err := writeUbisoftFile(context.Background(), dir, pf,
		staticFetcher(map[string][]byte{"a": []byte("AAAA")}), nil); err != nil {
		t.Fatal(err)
	}
}
