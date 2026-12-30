package quirks

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"strings"
	"sync"

	"github.com/akleizor/ccmorph/shim"
)

type imageStatus uint8

const (
	imageOK imageStatus = iota
	imageFixMediaType
	imageMalformed
)

type imageVerdict struct {
	status    imageStatus
	mediaType string
}

type imageFormat struct {
	mediaType string
	match     func([]byte) bool
	validate  func([]byte) bool
}

var imageFormats = []imageFormat{
	{
		mediaType: "image/png",
		match: func(b []byte) bool {
			return len(b) >= 8 && bytes.Equal(b[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
		},
		validate: validatePNG,
	},
	{
		mediaType: "image/jpeg",
		match:     func(b []byte) bool { return len(b) >= 3 && b[0] == 0xff && b[1] == 0xd8 && b[2] == 0xff },
		validate:  validateJPEG,
	},
	{
		mediaType: "image/gif",
		match: func(b []byte) bool {
			return len(b) >= 6 && (bytes.Equal(b[:6], []byte("GIF87a")) || bytes.Equal(b[:6], []byte("GIF89a")))
		},
		validate: validateGIF,
	},
	{
		mediaType: "image/webp",
		match: func(b []byte) bool {
			return len(b) >= 12 && bytes.Equal(b[:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP"))
		},
		validate: validateWebP,
	},
}

const (
	// maxDecodePixels bounds full pixel-buffer allocation during validation;
	// valid images above this size fall back to streaming framing checks.
	maxDecodePixels = 16_000_000
	imageCacheLimit = 512
)

var (
	cacheSep     = []byte{0}
	imageCacheMu sync.Mutex
	imageCache   = map[[32]byte]imageVerdict{}
)

// repairImageBlock validates a base64 image block in messages[*].content[*] or
// tool_result.content[*]. Valid images whose media_type matches their magic
// bytes produce no edit (preserving prompt-cache bytes verbatim). Valid images
// with a mismatched media_type have only source.media_type corrected. Corrupted
// or truncated images (e.g. a file read mid-write) are replaced with a text
// placeholder so a single broken image cannot poison every remaining turn of
// a shim-fronted session with HTTP 400.
func repairImageBlock(body []byte, block shim.Span, ms []shim.Member) (shim.Edit, bool) {
	srcSpan, ok := shim.FindMember(ms, "source")
	if !ok {
		return shim.Edit{}, false
	}
	src := shim.ObjectAt(body, srcSpan)
	if src == nil {
		return shim.Edit{}, false
	}
	if sp, ok := shim.FindMember(src, "type"); !ok || !isStr(body, sp, "base64") {
		return shim.Edit{}, false
	}
	mtSpan, hasMT := shim.FindMember(src, "media_type")
	declaredMT := ""
	if hasMT {
		if s, isString := shim.StringOf(body, mtSpan); isString {
			declaredMT = strings.ToLower(strings.TrimSpace(s))
		}
	}
	dataSpan, ok := shim.FindMember(src, "data")
	if !ok || body[dataSpan.Start] != '"' || dataSpan.End-dataSpan.Start < 2 {
		return omittedImageEdit(block, declaredMT), true
	}
	rawJSON := body[dataSpan.Start:dataSpan.End]
	v := cachedImageVerdict(declaredMT, rawJSON)
	switch v.status {
	case imageMalformed:
		return omittedImageEdit(block, declaredMT), true
	case imageFixMediaType:
		return shim.Edit{Start: mtSpan.Start, End: mtSpan.End, Raw: shim.Quote(v.mediaType)}, true
	}
	return shim.Edit{}, false
}

func omittedImageEdit(block shim.Span, mediaType string) shim.Edit {
	label := "image"
	if mediaType != "" {
		label = mediaType
	}
	return textBlockEdit(block, "[image omitted: malformed or truncated "+label+" could not be decoded]")
}

// cachedImageVerdict hashes the raw JSON string literal of source.data directly
// so repeat turns incur zero 500KB base64 unquote/copy allocations on cache hit.
func cachedImageVerdict(declaredMT string, rawDataLiteral []byte) imageVerdict {
	h := sha256.New()
	_, _ = io.WriteString(h, declaredMT)
	_, _ = h.Write(cacheSep)
	_, _ = h.Write(rawDataLiteral)
	var key [32]byte
	h.Sum(key[:0])

	imageCacheMu.Lock()
	if v, ok := imageCache[key]; ok {
		imageCacheMu.Unlock()
		return v
	}
	imageCacheMu.Unlock()

	v := validateBase64Image(declaredMT, rawDataLiteral)

	imageCacheMu.Lock()
	if len(imageCache) >= imageCacheLimit {
		clear(imageCache)
	}
	imageCache[key] = v
	imageCacheMu.Unlock()
	return v
}

func validateBase64Image(declaredMT string, rawDataLiteral []byte) imageVerdict {
	raw, err := decodeBase64Literal(rawDataLiteral)
	if err != nil || len(raw) == 0 {
		return imageVerdict{status: imageMalformed}
	}
	fmtDesc := matchImageFormat(raw)
	if fmtDesc == nil {
		if declaredMT == "" || isKnownImageMediaType(declaredMT) {
			return imageVerdict{status: imageMalformed}
		}
		// Leave unknown/future image formats untouched rather than false-positiving.
		return imageVerdict{status: imageOK}
	}
	if !fmtDesc.validate(raw) {
		return imageVerdict{status: imageMalformed}
	}
	if declaredMT != "" && declaredMT != fmtDesc.mediaType {
		return imageVerdict{status: imageFixMediaType, mediaType: fmtDesc.mediaType}
	}
	return imageVerdict{status: imageOK}
}

func decodeBase64Literal(rawLiteral []byte) ([]byte, error) {
	inner := rawLiteral[1 : len(rawLiteral)-1]
	if bytes.IndexByte(inner, '\\') >= 0 {
		inner = []byte(shim.Unquote(rawLiteral))
	}
	if len(bytes.TrimSpace(inner)) == 0 {
		return nil, nil
	}
	dst := make([]byte, base64.StdEncoding.DecodedLen(len(inner)))
	n, err := base64.StdEncoding.Decode(dst, inner)
	if err == nil {
		return dst[:n], nil
	}
	if !bytes.ContainsAny(inner, "\r\n \t") {
		return nil, err
	}
	compact := make([]byte, 0, len(inner))
	for _, c := range inner {
		if c != '\r' && c != '\n' && c != ' ' && c != '\t' {
			compact = append(compact, c)
		}
	}
	n, err = base64.StdEncoding.Decode(dst, compact)
	if err != nil {
		return nil, err
	}
	return dst[:n], nil
}

func matchImageFormat(raw []byte) *imageFormat {
	for i := range imageFormats {
		if imageFormats[i].match(raw) {
			return &imageFormats[i]
		}
	}
	return nil
}

func isKnownImageMediaType(mt string) bool {
	for i := range imageFormats {
		if imageFormats[i].mediaType == mt {
			return true
		}
	}
	return false
}

func validateDecodable(
	configFn func(io.Reader) (image.Config, error),
	decodeFn func(io.Reader) error,
	fallback func([]byte) bool,
	raw []byte,
) bool {
	cfg, err := configFn(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return false
	}
	if int64(cfg.Width)*int64(cfg.Height) <= maxDecodePixels {
		return decodeFn(bytes.NewReader(raw)) == nil
	}
	return fallback(raw)
}

func validatePNG(raw []byte) bool {
	return validateDecodable(
		png.DecodeConfig,
		func(r io.Reader) error { _, err := png.Decode(r); return err },
		validatePNGChunks,
		raw,
	)
}

// validatePNGChunks checks PNG chunk framing, IEEE CRC-32, IEND presence, and
// IDAT zlib completeness without allocating a full pixel buffer.
func validatePNGChunks(raw []byte) bool {
	pos := 8
	sawIHDR, sawIEND := false, false
	var idats []io.Reader
	for pos+12 <= len(raw) {
		clen := uint64(binary.BigEndian.Uint32(raw[pos : pos+4]))
		if uint64(pos)+12+clen > uint64(len(raw)) {
			return false
		}
		n := int(clen)
		ctype := raw[pos+4 : pos+8]
		cdata := raw[pos+8 : pos+8+n]
		wantCRC := binary.BigEndian.Uint32(raw[pos+8+n : pos+12+n])
		h := crc32.NewIEEE()
		_, _ = h.Write(ctype)
		_, _ = h.Write(cdata)
		if h.Sum32() != wantCRC {
			return false
		}
		switch string(ctype) {
		case "IHDR":
			if pos != 8 || n != 13 {
				return false
			}
			sawIHDR = true
		case "IDAT":
			idats = append(idats, bytes.NewReader(cdata))
		case "IEND":
			if n != 0 {
				return false
			}
			sawIEND = true
		}
		pos += 12 + n
		if sawIEND {
			break
		}
	}
	if !sawIHDR || !sawIEND || len(idats) == 0 {
		return false
	}
	zr, err := zlib.NewReader(io.MultiReader(idats...))
	if err != nil {
		return false
	}
	defer zr.Close()
	_, err = io.Copy(io.Discard, zr)
	return err == nil
}

func validateJPEG(raw []byte) bool {
	return validateDecodable(
		jpeg.DecodeConfig,
		func(r io.Reader) error { _, err := jpeg.Decode(r); return err },
		func(b []byte) bool { return bytes.Contains(b[max(2, len(b)-64):], []byte{0xff, 0xd9}) },
		raw,
	)
}

func validateGIF(raw []byte) bool {
	return validateDecodable(
		gif.DecodeConfig,
		func(r io.Reader) error { _, err := gif.DecodeAll(r); return err },
		func(b []byte) bool { return len(b) > 6 && b[len(b)-1] == 0x3b },
		raw,
	)
}

func validateWebP(raw []byte) bool {
	if len(raw) < 20 {
		return false
	}
	riffSize := uint64(binary.LittleEndian.Uint32(raw[4:8]))
	if riffSize < 12 || 8+riffSize > uint64(len(raw)) {
		return false
	}
	end := int(8 + riffSize)
	pos := 12
	hasImageChunk := false
	for pos < end {
		if pos+8 > end {
			return false
		}
		fourCC := string(raw[pos : pos+4])
		clen := uint64(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
		if uint64(pos)+8+clen > uint64(end) {
			return false
		}
		n := int(clen)
		switch fourCC {
		case "VP8 ", "VP8L", "VP8X":
			if n == 0 {
				return false
			}
			hasImageChunk = true
		}
		pos += 8 + n
		if n%2 == 1 && pos < end {
			pos++
		}
	}
	return hasImageChunk && pos == end
}
