package quirks

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"
)

func samplePNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sampleJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sampleGIF(t *testing.T) []byte {
	t.Helper()
	p := color.Palette{color.Black, color.White}
	img := image.NewPaletted(image.Rect(0, 0, 2, 2), p)
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sampleWebP() []byte {
	// Minimal RIFF WEBP container with a non-empty VP8L payload chunk.
	payload := []byte{0x2f, 0x00, 0x00, 0x00, 0x00, 0x00}
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	var riffLen [4]byte
	binary.LittleEndian.PutUint32(riffLen[:], uint32(4+8+len(payload)))
	buf.Write(riffLen[:])
	buf.WriteString("WEBP")
	buf.WriteString("VP8L")
	var chunkLen [4]byte
	binary.LittleEndian.PutUint32(chunkLen[:], uint32(len(payload)))
	buf.Write(chunkLen[:])
	buf.Write(payload)
	return buf.Bytes()
}

func imgBlock(mediaType, b64 string) string {
	return `{"type":"image","source":{"type":"base64","media_type":"` + mediaType + `","data":"` + b64 + `"}}`
}

func TestRepairImages(t *testing.T) {
	pngBytes := samplePNG(t)
	jpegBytes := sampleJPEG(t)
	gifBytes := sampleGIF(t)
	webpBytes := sampleWebP()

	validPNG := base64.StdEncoding.EncodeToString(pngBytes)
	validJPEG := base64.StdEncoding.EncodeToString(jpegBytes)
	validGIF := base64.StdEncoding.EncodeToString(gifBytes)
	validWebP := base64.StdEncoding.EncodeToString(webpBytes)

	// Truncated mid-IDAT (no CRC, no IEND) — the exact failure mode of reading a PNG mid-write.
	truncatedPNG := base64.StdEncoding.EncodeToString(pngBytes[:len(pngBytes)-16])
	// Corrupted PNG chunk CRC.
	badCRCPNGBytes := append([]byte(nil), pngBytes...)
	badCRCPNGBytes[len(badCRCPNGBytes)-13] ^= 0xff
	badCRCPNG := base64.StdEncoding.EncodeToString(badCRCPNGBytes)

	truncatedJPEG := base64.StdEncoding.EncodeToString(jpegBytes[:len(jpegBytes)/2])
	truncatedGIF := base64.StdEncoding.EncodeToString(gifBytes[:len(gifBytes)/2])
	truncatedWebP := base64.StdEncoding.EncodeToString(webpBytes[:len(webpBytes)-4])
	notAnImage := base64.StdEncoding.EncodeToString([]byte("<html>502 bad gateway</html>"))

	for _, tc := range []struct {
		name, in, want string // want "" means untouched
	}{
		{"valid PNG in tool_result untouched", `{` + result(imgBlock("image/png", validPNG)) + `}`, ""},
		{"valid JPEG in user message untouched", `{"messages":[{"role":"user","content":[` + imgBlock("image/jpeg", validJPEG) + `]}]}`, ""},
		{"valid GIF untouched", `{` + result(imgBlock("image/gif", validGIF)) + `}`, ""},
		{"valid WebP untouched", `{` + result(imgBlock("image/webp", validWebP)) + `}`, ""},
		{"url image source untouched", `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]}]}`, ""},
		{"unknown future format untouched", `{` + result(imgBlock("image/avif", notAnImage)) + `}`, ""},

		{"truncated PNG in tool_result replaced with placeholder",
			`{` + result(imgBlock("image/png", truncatedPNG)+`,`+imgBlock("image/jpeg", validJPEG)) + `}`,
			`{` + result(`{"type":"text","text":"[image omitted: malformed or truncated image/png could not be decoded]"},`+imgBlock("image/jpeg", validJPEG)) + `}`},
		{"bad CRC PNG replaced",
			`{` + result(imgBlock("image/png", badCRCPNG)) + `}`,
			`{` + result(`{"type":"text","text":"[image omitted: malformed or truncated image/png could not be decoded]"}`) + `}`},
		{"truncated JPEG in user message replaced",
			`{"messages":[{"role":"user","content":[` + imgBlock("image/jpeg", truncatedJPEG) + `,{"type":"text","text":"hi"}]}]}`,
			`{"messages":[{"role":"user","content":[{"type":"text","text":"[image omitted: malformed or truncated image/jpeg could not be decoded]"},{"type":"text","text":"hi"}]}]}`},
		{"truncated GIF replaced",
			`{` + result(imgBlock("image/gif", truncatedGIF)) + `}`,
			`{` + result(`{"type":"text","text":"[image omitted: malformed or truncated image/gif could not be decoded]"}`) + `}`},
		{"truncated WebP replaced",
			`{` + result(imgBlock("image/webp", truncatedWebP)) + `}`,
			`{` + result(`{"type":"text","text":"[image omitted: malformed or truncated image/webp could not be decoded]"}`) + `}`},
		{"HTML error saved as PNG replaced",
			`{` + result(imgBlock("image/png", notAnImage)) + `}`,
			`{` + result(`{"type":"text","text":"[image omitted: malformed or truncated image/png could not be decoded]"}`) + `}`},
		{"invalid base64 replaced",
			`{` + result(imgBlock("image/png", "not-valid-base64!!!")) + `}`,
			`{` + result(`{"type":"text","text":"[image omitted: malformed or truncated image/png could not be decoded]"}`) + `}`},
		{"empty data replaced",
			`{` + result(imgBlock("image/png", "")) + `}`,
			`{` + result(`{"type":"text","text":"[image omitted: malformed or truncated image/png could not be decoded]"}`) + `}`},

		{"mismatched media_type JPEG labeled as PNG repaired in place",
			`{` + result(imgBlock("image/png", validJPEG)) + `}`,
			`{` + result(imgBlock("image/jpeg", validJPEG)) + `}`},
		{"mismatched media_type PNG labeled as JPEG repaired in place",
			`{"messages":[{"role":"user","content":[` + imgBlock("image/jpeg", validPNG) + `]}]}`,
			`{"messages":[{"role":"user","content":[` + imgBlock("image/png", validPNG) + `]}]}`},

		{"dangling tool_reference and truncated image repaired together in document order",
			`{` + tools("Read") + `,` + result(`{"type":"tool_reference","tool_name":"Gone"},`+imgBlock("image/png", truncatedPNG)) + `}`,
			`{` + tools("Read") + `,` + result(`{"type":"text","text":"[tool_reference: Gone]"},{"type":"text","text":"[image omitted: malformed or truncated image/png could not be decoded]"}`) + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := repairRequest([]byte(tc.in))
			if tc.want == "" {
				if ok || got != nil {
					t.Fatalf("unexpected edit: %s", got)
				}
				return
			}
			if !ok || string(got) != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestValidatePNGChunks(t *testing.T) {
	raw := samplePNG(t)
	if !validatePNGChunks(raw) {
		t.Fatal("valid PNG failed validatePNGChunks")
	}
	if validatePNGChunks(raw[:len(raw)-12]) {
		t.Fatal("PNG missing IEND passed validatePNGChunks")
	}
	corrupt := append([]byte(nil), raw...)
	corrupt[15] ^= 0x01
	if validatePNGChunks(corrupt) {
		t.Fatal("PNG with bad IHDR CRC passed validatePNGChunks")
	}
}

func TestRepairImagesCacheAndWhitespaceBase64(t *testing.T) {
	validPNG := base64.StdEncoding.EncodeToString(samplePNG(t))
	wrapped := validPNG[:16] + `\n` + validPNG[16:]
	in := `{"messages":[{"role":"user","content":[` + imgBlock("image/png", wrapped) + `]}]}`
	if got, ok := repairRequest([]byte(in)); ok || got != nil {
		t.Fatalf("line-wrapped valid base64 PNG should pass untouched, got: %s", got)
	}
	// Second call hits cache and agrees.
	if got, ok := repairRequest([]byte(in)); ok || got != nil {
		t.Fatalf("cached valid PNG should pass untouched, got: %s", got)
	}
}
