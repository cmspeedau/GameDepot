package epic

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"errors"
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
	cdl.u8(0)                 // version
	cdl.u32(1)                // chunk count
	cdl.raw(make([]byte, 16)) // guid
	cdl.raw(make([]byte, 8))  // hash
	cdl.raw(make([]byte, 20)) // sha1
	cdl.u8(0)                 // group
	cdl.u32(0)                // window size, uncompressed
	cdl.i64(0)                // file size, int64: the compressed bytes to download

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

// ---------- chunk data list widths ----------

// TestSkipEpicChunksConsumesEpicOwnRecord pins the per-chunk width Epic actually writes:
// guid 16, hash 8, sha1 20, group 1, window 4 and a **signed 64-bit** file size — 57 bytes.
//
// The project read that last field as 32 bits, so every chunk left four bytes unconsumed.
// On the account that produced "chunk data list spans 114900 bytes, declared 1637334" the
// count was 28725, and 28725 × 4 is exactly 114900. A fixture written with the same wrong
// width agreed with the parser and could not see it, which is why this test drives the
// skipper directly instead of going through the fixture.
func TestSkipEpicChunksConsumesEpicOwnRecord(t *testing.T) {
	const n = 1000
	b := &epicBuf{}
	for i := 0; i < n; i++ {
		b.raw(make([]byte, 16)) // guid
		b.raw(make([]byte, 8))  // hash
		b.raw(make([]byte, 20)) // sha1
		b.u8(0)                 // group
		b.u32(0)                // window size
		b.i64(int64(i))         // file size
	}
	c := newEpicCursor(b.b)
	if err := skipEpicChunks(c, n, false); err != nil {
		t.Fatal(err)
	}
	if c.pos != len(b.b) {
		t.Errorf("cursor stopped at %d of %d: %d bytes per chunk, want %d",
			c.pos, len(b.b), c.pos/n, len(b.b)/n)
	}
	if len(b.b)/n != 57 {
		t.Errorf("record width = %d, want 57 as Epic writes it", len(b.b)/n)
	}
}

// TestSkipEpicChunksReadsTheSerialisationVersionTail covers the other half of the same
// reading: the secret GUID, compressed window and encryption tag are gated by the
// manifest's serialisation version, not by the chunk list's own version byte — so the
// caller must pass the header's value.
func TestSkipEpicChunksReadsTheSerialisationVersionTail(t *testing.T) {
	const n = 8
	b := &epicBuf{}
	for i := 0; i < n; i++ {
		b.raw(make([]byte, 16))
		b.raw(make([]byte, 8))
		b.raw(make([]byte, 20))
		b.u8(0)
		b.u32(0)
		b.i64(0)
		b.raw(make([]byte, 16)) // secret guid
		b.u32(0)                // compressed window size
		b.raw(make([]byte, 16)) // encryption tag
	}
	c := newEpicCursor(b.b)
	if err := skipEpicChunks(c, n, true); err != nil {
		t.Fatal(err)
	}
	if c.pos != len(b.b) {
		t.Errorf("cursor stopped at %d of %d, want the 93-byte record read whole", c.pos, len(b.b))
	}
	if len(b.b)/n != 93 {
		t.Errorf("versioned record width = %d, want 93", len(b.b)/n)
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
