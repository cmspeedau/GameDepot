// Package epic is the Epic Games Store adapter.
//
// Two things distinguish this provider from GOG. Content is addressed by opaque chunk
// GUIDs that several files can share, and the install manifest is a proprietary binary
// document that must be decoded before anything can be planned.
//
// The wire facts encoded here were worked out live in this project's archived predecessor
// (ADR-0009) and are reimplemented in Go. The binary layout is reverse engineered rather
// than officially specified: Epic publishes no format document, so every field below was
// confirmed against a real build manifest before it was trusted.

package epic

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"unicode/utf16"
)

// epicManifestMagic is the magic at offset 0 of every Epic binary build manifest.
const epicManifestMagic uint32 = 0x44BEC00C

// epicManifestHeaderSize is the header size before the compressed body. Manifests at or
// below serialisation version 21 carry exactly this many bytes; later versions append the
// secret GUID and encryption tag the launcher adds for protected builds.
const epicManifestHeaderSize uint32 = 41

// epicManifestMaxBytes bounds one manifest download. Real manifests are a few megabytes;
// the cap exists so a hostile or corrupt response cannot make the ingest buffer without
// bound.
const epicManifestMaxBytes int64 = 64 << 20

// Epic manifest storage flags, from the launcher's own flag byte.
const (
	epicStorageUncompressed uint8 = 0
	epicStorageCompressed   uint8 = 1
	epicStorageEncrypted    uint8 = 2
)

// epicMaxSerialisationVersion is the newest manifest serialisation this decoder knows.
// Beyond it the launcher adds fields this project has never seen a sample of.
const epicMaxSerialisationVersion uint32 = 24

// Epic manifest file flags; the only one this project honours is the unix executable bit.
const epicUnixExecutable uint8 = 0x4

// Decoder errors. They are sentinel values so callers can branch on the failure without
// matching messages, and wrapping keeps the sentinel available to errors.Is.
var (
	ErrManifestMagic     = errors.New("epic: manifest magic mismatch")
	ErrManifestVersion   = errors.New("epic: unsupported epic manifest version")
	ErrManifestChecksum  = errors.New("epic: epic manifest checksum mismatch")
	ErrManifestTruncated = errors.New("epic: epic manifest is truncated")
	ErrManifestStructure = errors.New("epic: epic manifest body structure is inconsistent")
	ErrManifestEncrypted = errors.New("epic: encrypted epic manifests are not supported")
)

// EpicManifestMeta is the install metadata one decoded manifest carries.
type EpicManifestMeta struct {
	DataVersion   int32
	FeatureLevel  int32
	IsFileData    bool
	AppID         uint32
	AppName       string
	BuildVersion  string
	LaunchExe     string
	LaunchCommand string
	PrereqIDs     []string
}

// EpicManifestChunkPart is one extent of a file inside the chunk stream.
type EpicManifestChunkPart struct {
	// Guid is Epic's opaque 128-bit chunk identifier, four little-endian words.
	Guid [4]uint32
	// Offset is the chunk-stream position this part starts at.
	Offset uint32
	// Size is the number of bytes this part contributes to the file.
	Size uint32
	// FileOffset is where the part lands inside the assembled file.
	FileOffset uint64
}

// EpicManifestFile is one file the build installs, with the chunks that carry it.
type EpicManifestFile struct {
	Path        string
	Symlink     string
	Sha1        string
	Flags       uint8
	InstallTags []string
	ChunkParts  []EpicManifestChunkPart
	// FileSize is the assembled size; it is the sum of the part sizes when the stream is
	// contiguous, which is how Epic's own writer lays files down.
	FileSize int64
}

// EpicManifestChunk is one entry of the chunk data list, kept because the download URL is
// built from more than the GUID: Epic names each chunk file after its 64-bit hash and its
// GUID under a group directory, and skipping the list left nothing to build a URL from.
type EpicManifestChunk struct {
	// Guid is Epic's opaque 128-bit chunk identifier, four little-endian words.
	Guid [4]uint32
	// Hash is the 64-bit value Epic puts in the chunk file name.
	Hash uint64
	// GroupNum is derived from the GUID, not stored per chunk: crc32 of the four packed
	// words, masked to 32 bits, modulo 100. legendary computes it the same way and reads
	// it from the file only when an older manifest supplies it.
	GroupNum uint32
	// SecretGuid selects the encrypted chunk path from serialisation version 22 on.
	SecretGuid [4]uint32
}

// EpicBinaryManifest is one decoded Epic build manifest.
type EpicBinaryManifest struct {
	Meta EpicManifestMeta
	// Version is the manifest's serialisation version from the header. It picks the chunk
	// directory (ChunksV2…V5) and the chunk file-name form, so it cannot be inferred from
	// a section's own version byte.
	Version uint32
	Files   []EpicManifestFile
	Chunks  []EpicManifestChunk

	chunkByGuid map[[4]uint32]EpicManifestChunk
}

// Chunk looks one chunk up by GUID, the way the downloader needs it: the file manifest list
// names chunks by GUID only, and the hash and group the URL is built from live in the chunk
// data list.
func (m *EpicBinaryManifest) Chunk(guid [4]uint32) (EpicManifestChunk, bool) {
	c, ok := m.chunkByGuid[guid]
	return c, ok
}

// ChunkPath builds the CDN-relative path for one chunk at this manifest's serialisation
// version.
//
// Epic's layout, as legendary's ChunkInfo.path writes it:
//
//	<22:  {ChunksVn}/{group:02d}/{hash:016X}_{GUID upper hex}.chunk
//	>=22: {ChunksVn}/{secret|plain}/{group:02d}/{hash_b64}_{guid_b64}.chunk
//
// The directory comes from the version, the hash is uppercase and fixed-width, and the GUID
// is four upper-case words concatenated. A lowercase hex GUID under a two-character group
// directory — which is what this project requested before — matches no Epic CDN path.
func (m *EpicBinaryManifest) ChunkPath(c EpicManifestChunk) string {
	dir := chunkDirName(m.Version)
	group := fmt.Sprintf("%02d", c.GroupNum%100)
	if m.Version >= 22 {
		secret := "plain"
		if c.SecretGuid != [4]uint32{} {
			secret = base64.RawURLEncoding.EncodeToString(packEpicGuid(c.SecretGuid))
		}
		return dir + "/" + secret + "/" + group + "/" +
			base64.RawURLEncoding.EncodeToString(packEpicHash(c.Hash)) + "_" +
			base64.RawURLEncoding.EncodeToString(packEpicGuid(c.Guid)) + ".chunk"
	}
	return fmt.Sprintf("%s/%s/%016X_%08X%08X%08X%08X.chunk",
		dir, group, c.Hash, c.Guid[0], c.Guid[1], c.Guid[2], c.Guid[3])
}

// chunkDirName is Epic's chunk tree name for a manifest serialisation version.
func chunkDirName(version uint32) string {
	switch {
	case version >= 22:
		return "ChunksV5"
	case version >= 15:
		return "ChunksV4"
	case version >= 6:
		return "ChunksV3"
	case version >= 3:
		return "ChunksV2"
	default:
		return "Chunks"
	}
}

func packEpicGuid(guid [4]uint32) []byte {
	out := make([]byte, 16)
	for i, w := range guid {
		binary.LittleEndian.PutUint32(out[i*4:], w)
	}
	return out
}

func packEpicHash(hash uint64) []byte {
	out := make([]byte, 8)
	binary.LittleEndian.PutUint64(out, hash)
	return out
}

// epicGroupNum derives the chunk group directory from the GUID, exactly as Epic's writer
// does: crc32 over the four packed little-endian words, masked to 32 bits, modulo 100.
func epicGroupNum(guid [4]uint32) uint32 {
	return crc32.ChecksumIEEE(packEpicGuid(guid)) % 100
}

// epicCursor walks a byte buffer with bounds checks. Every read is an error rather than a
// panic, because a manifest that runs past its declared size must fail loudly.
type epicCursor struct {
	data []byte
	pos  int
}

func newEpicCursor(data []byte) *epicCursor { return &epicCursor{data: data} }

func (c *epicCursor) seek(pos int) error {
	if pos < 0 || pos > len(c.data) {
		return ErrManifestTruncated
	}
	c.pos = pos
	return nil
}

func (c *epicCursor) read(n int) ([]byte, error) {
	if n < 0 || c.pos+n > len(c.data) {
		return nil, ErrManifestTruncated
	}
	b := c.data[c.pos : c.pos+n]
	c.pos += n
	return b, nil
}

func (c *epicCursor) u8() (uint8, error) {
	b, err := c.read(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (c *epicCursor) u32() (uint32, error) {
	b, err := c.read(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (c *epicCursor) u64() (uint64, error) {
	b, err := c.read(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

func (c *epicCursor) skip(n int) error {
	if n < 0 || c.pos+n > len(c.data) {
		return ErrManifestTruncated
	}
	c.pos += n
	return nil
}

func (c *epicCursor) i32() (int32, error) { v, err := c.u32(); return int32(v), err }

// fstring reads one Epic length-prefixed string: a signed 32-bit byte length whose sign
// selects ASCII (positive) or UTF-16LE (negative), followed by the bytes and the NUL
// terminator the ASCII form carries.
func (c *epicCursor) fstring() (string, error) {
	ln, err := c.i32()
	if err != nil {
		return "", err
	}
	if ln < 0 {
		n := int64(-2 * int64(ln))
		b, err := c.read(int(n) - 2)
		if err != nil {
			return "", err
		}
		if err := c.skip(2); err != nil { // two byte UTF-16 terminator
			return "", err
		}
		units := make([]uint16, 0, len(b)/2)
		for i := 0; i+1 < len(b); i += 2 {
			units = append(units, uint16(b[i])|uint16(b[i+1])<<8)
		}
		return string(utf16.Decode(units)), nil
	}
	if ln == 0 {
		return "", nil
	}
	b, err := c.read(int(ln) - 1)
	if err != nil {
		return "", err
	}
	if err := c.skip(1); err != nil { // string terminator
		return "", err
	}
	return string(b), nil
}

// ParseEpicBinaryManifest decodes an Epic binary build manifest.
//
// The container is a small fixed header, an optional zlib stream, and a body made of
// metadata, chunk-data-list, file-manifest-list and custom-fields sections. The sections
// are length prefixed, so each one can be located without parsing the ones before it.
//
// Any structural failure is reported through the sentinels; callers treat those as provider
// refusals rather than retrying with a different framing.
func ParseEpicBinaryManifest(blob []byte) (*EpicBinaryManifest, error) {
	c := newEpicCursor(blob)
	magic, err := c.u32()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
	}
	if magic != epicManifestMagic {
		return nil, fmt.Errorf("%w: 0x%08x", ErrManifestMagic, magic)
	}
	headerSize, err := c.u32()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
	}
	sizeUncompressed, err := c.u32()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
	}
	sizeCompressed, err := c.u32()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
	}
	checksum := make([]byte, 20)
	if _, err := c.read(20); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
	}
	copy(checksum, c.data[c.pos-20:c.pos])
	storedAs, err := c.u8()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
	}
	version, err := c.u32()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
	}
	if version > epicMaxSerialisationVersion {
		return nil, fmt.Errorf("%w: version %d", ErrManifestVersion, version)
	}
	if version >= 22 {
		if _, err := c.read(16); err != nil { // secret GUID
			return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
		}
		if _, err := c.read(16); err != nil { // encryption tag
			return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
		}
		if storedAs&epicStorageEncrypted != 0 {
			return nil, ErrManifestEncrypted
		}
	}
	if uint64(c.pos) != uint64(headerSize) {
		return nil, fmt.Errorf("%w: header is %d bytes, expected %d", ErrManifestStructure, c.pos, headerSize)
	}

	body := blob[c.pos:]
	if int64(len(body)) < int64(sizeCompressed) {
		return nil, ErrManifestTruncated
	}
	data := body[:sizeCompressed]
	if storedAs&epicStorageCompressed != 0 {
		dec, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
		}
		out, err := io.ReadAll(io.LimitReader(dec, int64(sizeUncompressed)+1))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrManifestTruncated, err)
		}
		if int64(len(out)) > int64(sizeUncompressed) {
			return nil, ErrManifestTruncated
		}
		sum := sha1.Sum(out)
		if !bytes.Equal(sum[:], checksum) {
			return nil, ErrManifestChecksum
		}
		data = out
	}

	m := &EpicBinaryManifest{Version: version}
	if err := parseEpicBody(data, m, version); err != nil {
		return nil, err
	}
	return m, nil
}

// parseEpicBody walks the metadata, chunk-data-list, file-manifest-list and custom-fields
// sections of a decompressed manifest, filling m. The serialisation version decides which
// per-chunk fields exist, so it comes from the header rather than from a section's own byte.
func parseEpicBody(data []byte, m *EpicBinaryManifest, version uint32) error {
	c := newEpicCursor(data)

	metaSize, err := c.u32()
	if err != nil {
		return fmt.Errorf("%w: metadata: %w", ErrManifestTruncated, err)
	}
	metaContentStart := c.pos
	metaEnd := metaContentStart + int(metaSize) - 4
	meta := newEpicCursor(data)
	if err := meta.seek(metaContentStart); err != nil {
		return fmt.Errorf("%w: metadata: %w", ErrManifestTruncated, err)
	}
	dataVersion, err := meta.u8()
	if err != nil {
		return fmt.Errorf("%w: metadata data version: %w", ErrManifestTruncated, err)
	}
	featureLevel, err := meta.u32()
	if err != nil {
		return fmt.Errorf("%w: metadata feature level: %w", ErrManifestTruncated, err)
	}
	isFileData, err := meta.u8()
	if err != nil {
		return fmt.Errorf("%w: metadata isFileData: %w", ErrManifestTruncated, err)
	}
	appID, err := meta.u32()
	if err != nil {
		return fmt.Errorf("%w: metadata app id: %w", ErrManifestTruncated, err)
	}
	appName, err := meta.fstring()
	if err != nil {
		return fmt.Errorf("%w: metadata app name: %w", ErrManifestTruncated, err)
	}
	buildVersion, err := meta.fstring()
	if err != nil {
		return fmt.Errorf("%w: metadata build version: %w", ErrManifestTruncated, err)
	}
	launchExe, err := meta.fstring()
	if err != nil {
		return fmt.Errorf("%w: metadata launch exe: %w", ErrManifestTruncated, err)
	}
	launchCommand, err := meta.fstring()
	if err != nil {
		return fmt.Errorf("%w: metadata launch command: %w", ErrManifestTruncated, err)
	}
	prereqCount, err := meta.u32()
	if err != nil {
		return fmt.Errorf("%w: metadata prereq count: %w", ErrManifestTruncated, err)
	}
	prereqIDs := make([]string, 0, prereqCount)
	for i := int64(0); int64(i) < int64(prereqCount); i++ {
		id, err := meta.fstring()
		if err != nil {
			return fmt.Errorf("%w: metadata prereq %d: %w", ErrManifestTruncated, i, err)
		}
		prereqIDs = append(prereqIDs, id)
	}
	if _, err = meta.fstring(); err != nil { // prereq name
		return fmt.Errorf("%w: metadata prereq name: %w", ErrManifestTruncated, err)
	}
	if _, err = meta.fstring(); err != nil { // prereq path
		return fmt.Errorf("%w: metadata prereq path: %w", ErrManifestTruncated, err)
	}
	if _, err = meta.fstring(); err != nil { // prereq args
		return fmt.Errorf("%w: metadata prereq args: %w", ErrManifestTruncated, err)
	}
	if dataVersion > 0 {
		if _, err = meta.fstring(); err != nil { // build id
			return fmt.Errorf("%w: metadata build id: %w", ErrManifestTruncated, err)
		}
	}
	if dataVersion > 1 {
		if _, err = meta.fstring(); err != nil { // uninstall action path
			return fmt.Errorf("%w: metadata uninstall path: %w", ErrManifestTruncated, err)
		}
		if _, err = meta.fstring(); err != nil { // uninstall action args
			return fmt.Errorf("%w: metadata uninstall args: %w", ErrManifestTruncated, err)
		}
	}
	if meta.pos != metaEnd {
		return fmt.Errorf("%w: metadata spans %d bytes, declared %d", ErrManifestStructure, metaEnd-metaContentStart, metaSize)
	}
	m.Meta = EpicManifestMeta{
		DataVersion:   int32(dataVersion),
		FeatureLevel:  int32(featureLevel),
		IsFileData:    isFileData != 0,
		AppID:         appID,
		AppName:       appName,
		BuildVersion:  buildVersion,
		LaunchExe:     launchExe,
		LaunchCommand: launchCommand,
		PrereqIDs:     prereqIDs,
	}

	c.seek(metaEnd)
	cdlSize, err := c.u32()
	if err != nil {
		return fmt.Errorf("%w: chunk data list: %w", ErrManifestTruncated, err)
	}
	cdlEnd := c.pos + int(cdlSize) - 4
	cdl := newEpicCursor(data)
	if err := cdl.seek(c.pos); err != nil { // cdl content starts after its size field
		return fmt.Errorf("%w: chunk data list: %w", ErrManifestTruncated, err)
	}
	// The chunk list carries its own version byte. It is consumed but not trusted: the
	// per-chunk fields Epic adds from 22 on are gated by the manifest's serialisation
	// version, which is what legendary keys on, not by this byte.
	if _, err := cdl.u8(); err != nil {
		return fmt.Errorf("%w: chunk data list version: %w", ErrManifestTruncated, err)
	}
	chunkCount, err := cdl.u32()
	if err != nil {
		return fmt.Errorf("%w: chunk data list count: %w", ErrManifestTruncated, err)
	}
	chunks, err := readEpicChunks(cdl, chunkCount)
	if err != nil {
		return fmt.Errorf("%w: chunk data list: %w", ErrManifestTruncated, err)
	}
	if version >= 22 {
		if err := readEpicChunkSecrets(cdl, chunks); err != nil {
			return fmt.Errorf("%w: chunk data list secrets: %w", ErrManifestTruncated, err)
		}
	}
	m.Chunks = chunks
	m.chunkByGuid = make(map[[4]uint32]EpicManifestChunk, len(chunks))
	for _, ch := range chunks {
		m.chunkByGuid[ch.Guid] = ch
	}
	if cdl.pos != cdlEnd {
		return fmt.Errorf("%w: chunk data list spans %d bytes, declared %d", ErrManifestStructure, cdlEnd-cdl.pos, cdlSize)
	}
	c.seek(cdlEnd)

	fmlSize, err := c.u32()
	if err != nil {
		return fmt.Errorf("%w: file manifest list: %w", ErrManifestTruncated, err)
	}
	fmlEnd := c.pos + int(fmlSize) - 4
	fml := newEpicCursor(data)
	if err := fml.seek(c.pos); err != nil {
		return fmt.Errorf("%w: file manifest list: %w", ErrManifestTruncated, err)
	}
	if err := parseEpicFiles(fml, m, fmlEnd); err != nil {
		return err
	}
	if fml.pos != fmlEnd {
		return fmt.Errorf("%w: file manifest list spans %d bytes, declared %d", ErrManifestStructure, fmlEnd-fml.pos, fmlSize)
	}

	c.seek(fmlEnd)
	customDataSize, err := c.u32()
	if err != nil {
		return fmt.Errorf("%w: custom fields: %w", ErrManifestTruncated, err)
	}
	if err := c.skip(int(customDataSize) - 4); err != nil {
		return fmt.Errorf("%w: custom fields: %w", ErrManifestTruncated, err)
	}
	if c.pos != fmlEnd+int(customDataSize) {
		return fmt.Errorf("%w: custom fields span %d bytes, declared %d", ErrManifestStructure, fmlEnd+int(customDataSize)-c.pos, customDataSize)
	}
	return nil
}

// readEpicChunks consumes one chunk-data-list body and returns its entries.
//
// Epic writes this section as six sweeps — all GUIDs, then all hashes, then all SHA-1s, then
// all group bytes, then all window sizes, then all file sizes — and legendary reads it in
// exactly that order. Walking it one record at a time is indistinguishable only when the
// list holds a single chunk, which is every fixture this project had until a live manifest
// exposed both the order and the widths: the file size is a signed 64-bit value, and reading
// it as 32 bits leaves four bytes unconsumed per chunk ("chunk data list spans 114900 bytes"
// across 28725 chunks).
//
// The stored group byte is consumed but not used. Epic's writer derives the group directory
// from the GUID, and legendary's property recomputes it on access, so the byte in the file is
// not what lands in the download URL.
func readEpicChunks(c *epicCursor, count uint32) ([]EpicManifestChunk, error) {
	chunks := make([]EpicManifestChunk, count)
	for i := uint32(0); i < count; i++ {
		guid, err := readEpicGuid(c)
		if err != nil {
			return nil, fmt.Errorf("chunk %d guid: %w", i, err)
		}
		chunks[i].Guid = guid
		chunks[i].GroupNum = epicGroupNum(guid)
	}
	for i := uint32(0); i < count; i++ {
		hash, err := c.u64()
		if err != nil {
			return nil, fmt.Errorf("chunk %d hash: %w", i, err)
		}
		chunks[i].Hash = hash
	}
	for i := uint32(0); i < count; i++ {
		if _, err := c.read(20); err != nil { // SHA-1 of the uncompressed chunk
			return nil, fmt.Errorf("chunk %d sha1: %w", i, err)
		}
	}
	for i := uint32(0); i < count; i++ {
		if _, err := c.read(1); err != nil { // stored group byte, superseded
			return nil, fmt.Errorf("chunk %d group: %w", i, err)
		}
	}
	for i := uint32(0); i < count; i++ {
		if _, err := c.u32(); err != nil { // window size, uncompressed
			return nil, fmt.Errorf("chunk %d window size: %w", i, err)
		}
	}
	for i := uint32(0); i < count; i++ {
		if _, err := c.read(8); err != nil { // file size, int64: the bytes to download
			return nil, fmt.Errorf("chunk %d file size: %w", i, err)
		}
	}
	return chunks, nil
}

// readEpicChunkSecrets consumes the serialisation-version-22 tail: three more sweeps —
// secret GUIDs, compressed window sizes and encryption tags. The secret GUID is kept
// because it selects the chunk path's middle segment.
func readEpicChunkSecrets(c *epicCursor, chunks []EpicManifestChunk) error {
	for i := range chunks {
		guid, err := readEpicGuid(c)
		if err != nil {
			return fmt.Errorf("chunk %d secret guid: %w", i, err)
		}
		chunks[i].SecretGuid = guid
	}
	for i := range chunks {
		if _, err := c.u32(); err != nil { // compressed window size
			return fmt.Errorf("chunk %d compressed window: %w", i, err)
		}
	}
	for i := range chunks {
		if _, err := c.read(16); err != nil { // encryption tag
			return fmt.Errorf("chunk %d encryption tag: %w", i, err)
		}
	}
	return nil
}

// readEpicGuid reads Epic's 128-bit chunk identifier as four little-endian words.
func readEpicGuid(c *epicCursor) ([4]uint32, error) {
	raw, err := c.read(16)
	if err != nil {
		return [4]uint32{}, err
	}
	var guid [4]uint32
	for i := 0; i < 4; i++ {
		guid[i] = binary.LittleEndian.Uint32(raw[i*4:])
	}
	return guid, nil
}

// parseEpicFiles reads one file-manifest-list body into the manifest's file list.
func parseEpicFiles(f *epicCursor, m *EpicBinaryManifest, end int) error {
	version, err := f.u8()
	if err != nil {
		return fmt.Errorf("%w: file manifest list version: %w", ErrManifestTruncated, err)
	}
	count, err := f.u32()
	if err != nil {
		return fmt.Errorf("%w: file manifest list count: %w", ErrManifestTruncated, err)
	}
	if end > len(f.data) {
		return ErrManifestTruncated
	}
	names := make([]string, count)
	for i := uint32(0); i < count; i++ {
		n, err := f.fstring()
		if err != nil {
			return fmt.Errorf("%w: file %d name: %w", ErrManifestTruncated, i, err)
		}
		names[i] = n
	}
	symlinks := make([]string, count)
	for i := uint32(0); i < count; i++ {
		s, err := f.fstring()
		if err != nil {
			return fmt.Errorf("%w: file %d symlink: %w", ErrManifestTruncated, i, err)
		}
		symlinks[i] = s
	}
	hashes := make([]string, count)
	for i := uint32(0); i < count; i++ {
		b, err := f.read(20)
		if err != nil {
			return fmt.Errorf("%w: file %d hash: %w", ErrManifestTruncated, i, err)
		}
		hashes[i] = hexSHA1(b)
	}
	flags := make([]uint8, count)
	for i := uint32(0); i < count; i++ {
		v, err := f.u8()
		if err != nil {
			return fmt.Errorf("%w: file %d flags: %w", ErrManifestTruncated, i, err)
		}
		flags[i] = v
	}
	tags := make([][]string, count)
	for i := uint32(0); i < count; i++ {
		n, err := f.u32()
		if err != nil {
			return fmt.Errorf("%w: file %d tag count: %w", ErrManifestTruncated, i, err)
		}
		list := make([]string, 0, n)
		for j := uint32(0); j < n; j++ {
			tag, err := f.fstring()
			if err != nil {
				return fmt.Errorf("%w: file %d tag %d: %w", ErrManifestTruncated, i, j, err)
			}
			list = append(list, tag)
		}
		tags[i] = list
	}
	parts := make([][]EpicManifestChunkPart, count)
	fileSizes := make([]int64, count)
	for i := uint32(0); i < count; i++ {
		n, err := f.u32()
		if err != nil {
			return fmt.Errorf("%w: file %d part count: %w", ErrManifestTruncated, i, err)
		}
		list := make([]EpicManifestChunkPart, 0, n)
		var fileSize int64
		for j := uint32(0); j < n; j++ {
			entrySize, err := f.u32()
			if err != nil {
				return fmt.Errorf("%w: file %d part %d entry size: %w", ErrManifestTruncated, i, j, err)
			}
			part := EpicManifestChunkPart{FileOffset: uint64(fileSize)}
			part.Guid[0], err = f.u32()
			if err != nil {
				return fmt.Errorf("%w: file %d part %d guid: %w", ErrManifestTruncated, i, j, err)
			}
			part.Guid[1], err = f.u32()
			if err != nil {
				return fmt.Errorf("%w: file %d part %d guid: %w", ErrManifestTruncated, i, j, err)
			}
			part.Guid[2], err = f.u32()
			if err != nil {
				return fmt.Errorf("%w: file %d part %d guid: %w", ErrManifestTruncated, i, j, err)
			}
			part.Guid[3], err = f.u32()
			if err != nil {
				return fmt.Errorf("%w: file %d part %d guid: %w", ErrManifestTruncated, i, j, err)
			}
			part.Offset, err = f.u32()
			if err != nil {
				return fmt.Errorf("%w: file %d part %d offset: %w", ErrManifestTruncated, i, j, err)
			}
			part.Size, err = f.u32()
			if err != nil {
				return fmt.Errorf("%w: file %d part %d size: %w", ErrManifestTruncated, i, j, err)
			}
			if int64(entrySize) < 28 {
				return fmt.Errorf("%w: file %d part %d entry size %d is below the minimum", ErrManifestTruncated, i, j, entrySize)
			}
			if err := f.skip(int(entrySize) - 28); err != nil { // trailing bytes the format allows
				return fmt.Errorf("%w: file %d part %d: %w", ErrManifestTruncated, i, j, err)
			}
			list = append(list, part)
			fileSize += int64(part.Size)
		}
		parts[i] = list
		fileSizes[i] = fileSize
	}
	if version >= 1 {
		// Two passes, not one per file: Epic writes each field of the list as its own
		// sweep over all files, exactly like the chunk list. Reading the MD5 flag and the
		// MIME string together per file desyncs after the first entry and reads the next
		// file's bytes as a string length — which is how a real Satisfactory manifest
		// failed with "file 1 mime: manifest is truncated" while file 0 decoded fine.
		for i := uint32(0); i < count; i++ {
			hasMD5, err := f.u32()
			if err != nil {
				return fmt.Errorf("%w: file %d md5 flag: %w", ErrManifestTruncated, i, err)
			}
			if hasMD5 != 0 {
				if _, err := f.read(16); err != nil { // MD5
					return fmt.Errorf("%w: file %d md5: %w", ErrManifestTruncated, i, err)
				}
			}
		}
		for i := uint32(0); i < count; i++ {
			if _, err := f.fstring(); err != nil { // MIME type
				return fmt.Errorf("%w: file %d mime: %w", ErrManifestTruncated, i, err)
			}
		}
	}
	if version > 1 {
		// SHA-256 is its own pass, after MD5 and after MIME — the same sweep-per-field
		// rule as every other field in this section.
		for i := uint32(0); i < count; i++ {
			if _, err := f.read(32); err != nil { // SHA-256
				return fmt.Errorf("%w: file %d sha256: %w", ErrManifestTruncated, i, err)
			}
		}
	}

	m.Files = make([]EpicManifestFile, 0, count)
	for i := uint32(0); i < count; i++ {
		m.Files = append(m.Files, EpicManifestFile{
			Path:        names[i],
			Symlink:     symlinks[i],
			Sha1:        hashes[i],
			Flags:       flags[i],
			InstallTags: tags[i],
			ChunkParts:  parts[i],
			FileSize:    fileSizes[i],
		})
	}
	return nil
}

func hexSHA1(b []byte) string {
	const hexDigits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, x := range b {
		out = append(out, hexDigits[x>>4], hexDigits[x&0xf])
	}
	return string(out)
}
