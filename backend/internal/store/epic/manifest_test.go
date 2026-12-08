package epic

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// ---------- manifest builder (test fixture) ----------

type epicBuf struct {
	b []byte
}

func (b *epicBuf) u8(v uint8)   { b.b = append(b.b, v) }
func (b *epicBuf) u32(v uint32) { b.b = append(b.b, byte(v), byte(v>>8), byte(v>>16), byte(v>>24)) }
func (b *epicBuf) i32(v int32)  { b.u32(uint32(v)) }
func (b *epicBuf) i64(v int64) {
	b.b = append(b.b, byte(v), byte(v>>8), byte(v>>16), byte(v>>24),
		byte(v>>32), byte(v>>40), byte(v>>48), byte(v>>56))
}
func (b *epicBuf) raw(bs []byte) { b.b = append(b.b, bs...) }
func (b *epicBuf) fstr(s string) {
	if s == "" {
		b.i32(0)
		return
	}
	b.i32(int32(len(s) + 1))
	b.raw([]byte(s))
	b.u8(0)
}

func zlibCompress(b []byte) []byte {
	var buf bytes.Buffer
	w, err := zlib.NewWriterLevel(&buf, zlib.DefaultCompression)
	if err != nil {
		panic(err)
	}
	if _, err := w.Write(b); err != nil {
		panic(err)
	}
	if err := w.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// epicManifest builds one compressed Epic binary manifest out of metadata and files. Every
// body section is written as a size field followed by its content, which is the layout the
// decoder walks.
func epicManifest(m EpicManifestMeta, files []EpicManifestFile) []byte {
	return epicManifestVersioned(m, files, 0)
}

// epicManifestVersioned writes the file-manifest-list at the given version. Version 1 adds
// the MD5 and MIME passes and version 2 the SHA-256 pass, each a sweep over every file the
// way Epic lays the section out.
func epicManifestVersioned(m EpicManifestMeta, files []EpicManifestFile, fmlVersion uint8) []byte {
	meta := &epicBuf{}
	meta.u8(0)   // dataVersion
	meta.u32(17) // featureLevel
	meta.u8(0)   // isFileData
	meta.u32(0)  // appID
	meta.fstr(m.AppName)
	meta.fstr(m.BuildVersion)
	meta.fstr(m.LaunchExe)
	meta.fstr(m.LaunchCommand)
	meta.u32(0)   // prereq count
	meta.fstr("") // prereq name
	meta.fstr("") // prereq path
	meta.fstr("") // prereq args

	cdl := &epicBuf{}
	cdl.u8(0) // version
	// The chunk list is built from the GUIDs the file list actually references, because
	// the downloader looks each one up to get the hash and group its URL is named after.
	// A fixture whose list holds an unrelated chunk passes here and fails on Epic, which
	// is exactly the mistake the live manifest just exposed.
	var guids [][4]uint32
	seen := map[[4]uint32]bool{}
	for _, f := range files {
		for _, p := range f.ChunkParts {
			if !seen[p.Guid] {
				seen[p.Guid] = true
				guids = append(guids, p.Guid)
			}
		}
	}
	cdl.u32(uint32(len(guids)))
	for _, g := range guids { // sweep 1: guids
		for _, w := range g {
			cdl.u32(w)
		}
	}
	for range guids { // sweep 2: hashes
		cdl.i64(0)
	}
	for range guids { // sweep 3: sha1s
		cdl.raw(make([]byte, 20))
	}
	for range guids { // sweep 4: stored group bytes, superseded by the crc32
		cdl.u8(0)
	}
	for range guids { // sweep 5: window sizes, uncompressed
		cdl.u32(0)
	}
	for range guids { // sweep 6: file sizes, int64: the compressed bytes to download
		cdl.i64(0)
	}

	fml := &epicBuf{}
	fml.u8(fmlVersion)
	fml.u32(uint32(len(files)))
	// Each field is its own sweep over every file, exactly as Epic writes the chunk list.
	// Writing one record per file here would agree with an interleaved reader and hide the
	// provider — which is what happened, because every fixture so far held a single file,
	// where the two layouts are indistinguishable.
	for i := range files {
		fml.fstr(files[i].Path)
	}
	for i := range files {
		fml.fstr(files[i].Symlink)
	}
	for range files {
		fml.raw(make([]byte, 20)) // sha1
	}
	for i := range files {
		fml.u8(files[i].Flags)
	}
	for range files {
		fml.u32(0) // install tag count
	}
	for i := range files {
		parts := files[i].ChunkParts
		fml.u32(uint32(len(parts)))
		for j := range parts {
			part := parts[j]
			fml.u32(28) // entry size
			guid := make([]byte, 16)
			binary.LittleEndian.PutUint32(guid[0:4], part.Guid[0])
			binary.LittleEndian.PutUint32(guid[4:8], part.Guid[1])
			binary.LittleEndian.PutUint32(guid[8:12], part.Guid[2])
			binary.LittleEndian.PutUint32(guid[12:16], part.Guid[3])
			fml.raw(guid)
			fml.u32(uint32(part.Offset))
			fml.u32(uint32(part.Size))
		}
	}
	if fmlVersion >= 1 {
		// MD5 presence for every file, then the MIME strings — two passes, not one
		// per file. Feature level 19 onward.
		for range files {
			fml.u32(0) // no MD5
		}
		for range files {
			fml.fstr("application/octet-stream")
		}
	}
	if fmlVersion >= 2 {
		for range files {
			fml.raw(make([]byte, 32)) // sha256
		}
	}

	custom := &epicBuf{}
	custom.u8(0)  // version
	custom.u32(0) // count

	body := &epicBuf{}
	body.u32(uint32(4 + len(meta.b)))
	body.raw(meta.b)
	body.u32(uint32(4 + len(cdl.b)))
	body.raw(cdl.b)
	body.u32(uint32(4 + len(fml.b)))
	body.raw(fml.b)
	body.u32(uint32(4 + len(custom.b)))
	body.raw(custom.b)

	compressed := zlibCompress(body.b)
	sum := sha1.Sum(body.b)
	out := &epicBuf{}
	out.u32(0x44BEC00C)
	out.u32(41)
	out.u32(uint32(len(body.b)))     // sizeUncompressed
	out.u32(uint32(len(compressed))) // sizeCompressed
	out.raw(sum[:])
	out.u8(1)   // compressed
	out.u32(17) // version
	out.raw(compressed)
	return out.b
}

// epicChunkContainer wraps payload bytes the way Epic's CDN serves one chunk: a header that
// names the GUID, the hash and the payload length, then a zlib stream. The header is 66
// bytes at header version 3, which is what legendary's Chunk.write produces.
func epicChunkContainer(guid [4]uint32, payload []byte) []byte {
	compressed := zlibCompress(payload)
	b := &epicBuf{}
	b.u32(0xB1FE3AA2) // magic
	b.u32(3)          // header version
	b.u32(66)         // header size
	b.u32(uint32(len(compressed)))
	for _, w := range guid {
		b.u32(w)
	}
	b.i64(0)                    // hash
	b.u8(1)                     // storedAs: compressed
	b.raw(make([]byte, 20))     // sha1
	b.u8(3)                     // hash type
	b.u32(uint32(len(payload))) // uncompressed size
	b.raw(compressed)
	return b.b
}

// TestChunkPathMatchesEpicNaming pins the download path Epic actually serves. The project
// requested a lowercase hex GUID under a two-character directory taken from the GUID itself,
// which matches nothing on Epic's CDN: the directory depends on the manifest's serialisation
// version, the group is a crc32 of the packed GUID modulo 100, and the file name carries the
// chunk's 64-bit hash in upper-case hex before the upper-case GUID.
func TestChunkPathMatchesEpicNaming(t *testing.T) {
	guid := [4]uint32{0x11223344, 0x55667788, 0x99AABBCC, 0xDDEEFF00}
	chunk := EpicManifestChunk{Guid: guid, Hash: 0x0123456789ABCDEF, GroupNum: epicGroupNum(guid)}
	m := &EpicBinaryManifest{Version: 17, Chunks: []EpicManifestChunk{chunk}}
	m.chunkByGuid = map[[4]uint32]EpicManifestChunk{guid: chunk}

	got := m.ChunkPath(chunk)
	want := fmt.Sprintf("ChunksV4/%02d/%016X_%08X%08X%08X%08X.chunk",
		chunk.GroupNum, chunk.Hash, guid[0], guid[1], guid[2], guid[3])
	if got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	if chunk.GroupNum >= 100 {
		t.Errorf("group = %d, want the crc32 modulo 100", chunk.GroupNum)
	}
	// The directory follows the version, not a guess.
	for _, tc := range []struct {
		version uint32
		dir     string
	}{{2, "Chunks"}, {3, "ChunksV2"}, {6, "ChunksV3"}, {15, "ChunksV4"}, {22, "ChunksV5"}} {
		if name := chunkDirName(tc.version); name != tc.dir {
			t.Errorf("version %d directory = %q, want %q", tc.version, name, tc.dir)
		}
	}

	// Version 22 switches to the base64 form with the secret segment.
	encrypted := &EpicBinaryManifest{Version: 22}
	chunk.SecretGuid = [4]uint32{1, 2, 3, 4}
	path := encrypted.ChunkPath(chunk)
	if !strings.HasPrefix(path, "ChunksV5/") || !strings.Contains(path, ".chunk") {
		t.Errorf("version 22 path = %q, want the ChunksV5 base64 form", path)
	}
	if strings.Contains(path, "0123456789ABCDEF") {
		t.Errorf("version 22 path = %q, want base64 segments, not hex", path)
	}
	// A zero secret GUID is the "plain" branch.
	chunk.SecretGuid = [4]uint32{}
	if p := encrypted.ChunkPath(chunk); !strings.Contains(p, "/plain/") {
		t.Errorf("path = %q, want the plain segment when there is no secret", p)
	}

	// The lookup the downloader depends on: a GUID the list does not hold is an error,
	// not a silent wrong URL.
	if _, ok := m.Chunk([4]uint32{7, 7, 7, 7}); ok {
		t.Error("an unknown GUID resolved")
	}
	if _, ok := m.Chunk(guid); !ok {
		t.Error("the chunk list does not resolve the GUID the file list references")
	}
}

// TestDecodeEpicChunkInflatesTheContainer covers the chunk body itself: the CDN response is
// a container with a 66-byte header and a zlib payload, so the file bytes are what comes out
// of the stream, not what goes in.
func TestDecodeEpicChunkInflatesTheContainer(t *testing.T) {
	guid := [4]uint32{9, 8, 7, 6}
	payload := []byte("the bytes the installed file holds")
	raw := epicChunkContainer(guid, payload)

	chunk, err := decodeEpicChunk(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !bytes.Equal(chunk.Data, payload) {
		t.Errorf("data = %q, want the inflated payload", chunk.Data)
	}
	if chunk.Guid != guid {
		t.Errorf("guid = %x, want %x", chunk.Guid, guid)
	}

	// A body that is not a chunk container must be refused: that is what makes a wrong
	// CDN mirror fall through to the next instead of writing garbage into the install.
	if _, err := decodeEpicChunk([]byte("<html>not found</html>")); err == nil {
		t.Error("a non-container body decoded")
	} else if !strings.Contains(err.Error(), "magic") {
		t.Errorf("err = %v, want it to name the magic", err)
	}

	// Truncated payload: declared longer than the body holds.
	short := append([]byte{}, raw[:len(raw)-5]...)
	if _, err := decodeEpicChunk(short); err == nil {
		t.Error("a truncated chunk payload decoded")
	}
}

// TestDecodeEpicChunkRefusesEncryptedWithoutSecrets keeps an encrypted chunk from producing
// bytes nobody can interpret.
func TestDecodeEpicChunkRefusesEncryptedWithoutSecrets(t *testing.T) {
	b := &epicBuf{}
	b.u32(0xB1FE3AA2)
	b.u32(3)  // header version
	b.u32(66) // header size
	b.u32(4)  // compressed size
	for _, w := range [4]uint32{1, 2, 3, 4} {
		b.u32(w)
	}
	b.i64(0)  // hash
	b.u8(0x2) // storedAs: encrypted
	b.raw(make([]byte, 20))
	b.u8(3)
	b.u32(4)
	b.raw([]byte("data"))

	if _, err := decodeEpicChunk(b.b); !errors.Is(err, ErrChunkEncrypted) {
		t.Fatalf("err = %v, want ErrChunkEncrypted", err)
	}
}

// ---------- chunk data list: passes, widths and the values the URL needs ----------

// TestReadEpicChunksFollowsEpicOwnPasses pins the chunk list's layout: Epic writes six
// sweeps — all GUIDs, then all hashes, then all SHA-1s, then all group bytes, then all
// window sizes, then all file sizes — and the file size is a signed 64-bit value.
//
// Two mistakes lived here at once. Reading the list as one record per chunk is invisible
// unless the list holds more than one entry, and reading the file size as 32 bits leaves
// four bytes unconsumed per chunk: the live build reported "chunk data list spans 114900
// bytes" with 28725 chunks, and 28725 × 4 is exactly that. The values are checked as well as
// the boundary, because the download URL is built from the hash and the GUID.
func TestReadEpicChunksFollowsEpicOwnPasses(t *testing.T) {
	const n = 1000
	b := &epicBuf{}
	for i := 0; i < n; i++ { // guids
		b.u32(uint32(i))
		b.u32(uint32(i * 2))
		b.u32(uint32(i * 3))
		b.u32(uint32(i * 4))
	}
	for i := 0; i < n; i++ { // hashes
		b.i64(int64(i) * 7)
	}
	for i := 0; i < n; i++ { // sha1s
		b.raw(make([]byte, 20))
	}
	for i := 0; i < n; i++ { // stored group bytes, superseded by the crc32
		b.u8(byte(i % 100))
	}
	for i := 0; i < n; i++ { // window sizes
		b.u32(1024)
	}
	for i := 0; i < n; i++ { // file sizes, int64
		b.i64(int64(i) * 11)
	}

	c := newEpicCursor(b.b)
	chunks, err := readEpicChunks(c, n)
	if err != nil {
		t.Fatal(err)
	}
	if c.pos != len(b.b) {
		t.Fatalf("cursor stopped at %d of %d: the sweeps are %d bytes per chunk, want %d",
			c.pos, len(b.b), c.pos/n, len(b.b)/n)
	}
	if len(b.b)/n != 57 {
		t.Errorf("record width = %d, want 57 as Epic writes it", len(b.b)/n)
	}
	last := chunks[n-1]
	want := EpicManifestChunk{
		Guid:     [4]uint32{uint32(n - 1), uint32((n - 1) * 2), uint32((n - 1) * 3), uint32((n - 1) * 4)},
		Hash:     uint64(n-1) * 7,
		GroupNum: epicGroupNum([4]uint32{uint32(n - 1), uint32((n - 1) * 2), uint32((n - 1) * 3), uint32((n - 1) * 4)}),
	}
	if last.Guid != want.Guid || last.Hash != want.Hash {
		t.Errorf("last chunk = %+v, want %+v: a pass read out of order scrambles the URL", last, want)
	}
	if last.GroupNum >= 100 {
		t.Errorf("group number = %d, want the crc32 modulo 100", last.GroupNum)
	}
}

// TestReadEpicChunkSecretsFollowsTheVersionTail covers the serialisation-version-22 fields:
// three more sweeps after the six, gated by the header's version rather than the chunk
// list's own byte.
func TestReadEpicChunkSecretsFollowsTheVersionTail(t *testing.T) {
	const n = 8
	b := &epicBuf{}
	for i := 0; i < n; i++ {
		b.u32(uint32(i + 1))
		b.u32(0)
		b.u32(0)
		b.u32(0)
	}
	for i := 0; i < n; i++ { // hashes, sha1s, groups, windows, file sizes
		b.i64(0)
	}
	for i := 0; i < n; i++ {
		b.raw(make([]byte, 20))
	}
	for i := 0; i < n; i++ {
		b.u8(0)
	}
	for i := 0; i < n; i++ {
		b.u32(0)
	}
	for i := 0; i < n; i++ {
		b.i64(0)
	}
	base := len(b.b)
	for i := 0; i < n; i++ { // secret guids
		b.raw(make([]byte, 16))
	}
	for i := 0; i < n; i++ { // compressed window sizes
		b.u32(0)
	}
	for i := 0; i < n; i++ { // encryption tags
		b.raw(make([]byte, 16))
	}

	c := newEpicCursor(b.b)
	chunks, err := readEpicChunks(c, n)
	if err != nil {
		t.Fatal(err)
	}
	if c.pos != base {
		t.Fatalf("main sweeps stopped at %d, want %d: %d bytes per chunk", c.pos, base, c.pos/n)
	}
	if err := readEpicChunkSecrets(c, chunks); err != nil {
		t.Fatal(err)
	}
	if c.pos != len(b.b) {
		t.Errorf("tail stopped at %d of %d, want the 93-byte record read whole", c.pos, len(b.b))
	}
}

// TestFileManifestListTailIsReadInFieldPasses is the live failure: a real Satisfactory
// manifest decoded through the chunk list and then died at "file 1 mime: manifest is
// truncated". Epic writes the MD5 flags for every file, then the MIME strings for every
// file — reading the two together per file desyncs after entry 0, so file 0 parses and
// file 1 reads the next file's bytes as a string length.
//
// Three files are the minimum that distinguishes the two layouts; every earlier fixture
// held one file, where they are identical.
func TestFileManifestListTailIsReadInFieldPasses(t *testing.T) {
	files := []EpicManifestFile{
		{Path: "Game/Bin/x64/App.exe", Sha1: hexSHA1(make([]byte, 20)), Flags: epicUnixExecutable,
			ChunkParts: []EpicManifestChunkPart{{
				Guid: [4]uint32{1, 2, 3, 4}, Size: 1024}}},
		{Path: "Game/Content/a.pak", Sha1: hexSHA1(make([]byte, 20)),
			ChunkParts: []EpicManifestChunkPart{{
				Guid: [4]uint32{5, 6, 7, 8}, Size: 2048}}},
		{Path: "Game/Content/b.pak", Sha1: hexSHA1(make([]byte, 20)),
			ChunkParts: []EpicManifestChunkPart{{
				Guid: [4]uint32{9, 10, 11, 12}, Size: 4096}}},
	}
	for _, version := range []uint8{1, 2} {
		blob := epicManifestVersioned(
			EpicManifestMeta{AppName: "CrabEA", BuildVersion: "523335.628", LaunchExe: "Game/Bin/x64/App.exe"},
			files, version)
		parsed, err := ParseEpicBinaryManifest(blob)
		if err != nil {
			t.Fatalf("file list version %d: %v", version, err)
		}
		if len(parsed.Files) != len(files) {
			t.Fatalf("version %d parsed %d files, want %d", version, len(parsed.Files), len(files))
		}
		// Every name must still line up with its own parts, not with the pass order.
		for i, want := range files {
			if parsed.Files[i].Path != want.Path {
				t.Errorf("version %d file %d path = %q, want %q", version, i, parsed.Files[i].Path, want.Path)
			}
			if parsed.Files[i].FileSize != int64(want.ChunkParts[0].Size) {
				t.Errorf("version %d file %d size = %d, want %d",
					version, i, parsed.Files[i].FileSize, want.ChunkParts[0].Size)
			}
		}
	}
}

// ---------- header ----------

func TestParseEpicManifestRejectsBadMagic(t *testing.T) {
	blob := epicManifest(EpicManifestMeta{}, nil)
	blob[0] = 0x0d
	if _, err := ParseEpicBinaryManifest(blob); !errors.Is(err, ErrManifestMagic) {
		t.Fatalf("err = %v, want ErrManifestMagic", err)
	}
}

func TestParseEpicManifestRejectsUnsupportedVersion(t *testing.T) {
	blob := epicManifest(EpicManifestMeta{}, nil)
	binary.LittleEndian.PutUint32(blob[37:41], 25)
	if _, err := ParseEpicBinaryManifest(blob); !errors.Is(err, ErrManifestVersion) {
		t.Fatalf("err = %v, want ErrManifestVersion", err)
	}
}

func TestParseEpicManifestRejectsChecksumMismatch(t *testing.T) {
	blob := epicManifest(EpicManifestMeta{}, nil)
	blob[20] ^= 0xff
	if _, err := ParseEpicBinaryManifest(blob); !errors.Is(err, ErrManifestChecksum) {
		t.Fatalf("err = %v, want ErrManifestChecksum", err)
	}
}

func TestParseEpicManifestRejectsTruncated(t *testing.T) {
	blob := epicManifest(EpicManifestMeta{}, nil)
	if _, err := ParseEpicBinaryManifest(blob[:10]); !errors.Is(err, ErrManifestTruncated) {
		t.Fatalf("err = %v, want ErrManifestTruncated", err)
	}
}

func TestParseEpicManifestRejectsBadHeaderSize(t *testing.T) {
	blob := epicManifest(EpicManifestMeta{}, nil)
	binary.LittleEndian.PutUint32(blob[4:8], 40)
	if _, err := ParseEpicBinaryManifest(blob); !errors.Is(err, ErrManifestStructure) {
		t.Fatalf("err = %v, want ErrManifestStructure", err)
	}
}

// ---------- happy path ----------

func TestParseEpicManifestDecodesMetadataAndFiles(t *testing.T) {
	meta := EpicManifestMeta{
		DataVersion:   0,
		FeatureLevel:  17,
		AppName:       "Hitman",
		BuildVersion:  "4226454",
		LaunchExe:     "Retail/HITMAN.exe",
		LaunchCommand: "",
	}
	files := []EpicManifestFile{{
		Path:       "Retail/HITMAN.exe",
		Symlink:    "",
		Sha1:       hexSHA1(make([]byte, 20)),
		Flags:      4,
		ChunkParts: []EpicManifestChunkPart{{Guid: [4]uint32{0xd226bbce, 0x40bd441d, 0x7d37c1b0, 0x5b087b93}, Offset: 0, Size: 32369656, FileOffset: 0}},
		FileSize:   32369656,
	}}
	parsed, err := ParseEpicBinaryManifest(epicManifest(meta, files))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Meta.AppName != "Hitman" || parsed.Meta.BuildVersion != "4226454" {
		t.Fatalf("meta = %+v", parsed.Meta)
	}
	if parsed.Meta.LaunchExe != "Retail/HITMAN.exe" {
		t.Fatalf("launch exe = %q", parsed.Meta.LaunchExe)
	}
	if len(parsed.Files) != 1 {
		t.Fatalf("files = %d, want 1", len(parsed.Files))
	}
	f := parsed.Files[0]
	if f.Path != "Retail/HITMAN.exe" || f.Symlink != "" || f.Flags != 4 {
		t.Fatalf("file = %+v", f)
	}
	if f.Sha1 != hexSHA1(make([]byte, 20)) || f.FileSize != 32369656 {
		t.Fatalf("file hashes = %q / %d", f.Sha1, f.FileSize)
	}
	if len(f.ChunkParts) != 1 || f.ChunkParts[0].Size != 32369656 || f.ChunkParts[0].FileOffset != 0 {
		t.Fatalf("chunk parts = %+v", f.ChunkParts)
	}
}
