package ipa

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"howett.net/plist"
)

func makeChunk(chunkType string, data []byte) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(data)))
	buf.WriteString(chunkType)
	buf.Write(data)
	h := crc32.NewIEEE()
	_, _ = h.Write([]byte(chunkType))
	_, _ = h.Write(data)
	_ = binary.Write(&buf, binary.BigEndian, h.Sum32())
	return buf.Bytes()
}

func buildTestCgBIPNG(w, h int, r, g, b, a uint8) []byte {
	var out bytes.Buffer
	out.Write(pngSignature)
	out.Write(makeChunk("CgBI", []byte{0x50, 0x00, 0x20, 0x02}))

	var ihdr bytes.Buffer
	_ = binary.Write(&ihdr, binary.BigEndian, uint32(w))
	_ = binary.Write(&ihdr, binary.BigEndian, uint32(h))
	ihdr.Write([]byte{8, 6, 0, 0, 0})
	out.Write(makeChunk("IHDR", ihdr.Bytes()))

	// Premultiply RGB by alpha and store in BGRA order with filter=0 per row
	pr := uint8(int(r) * int(a) / 255)
	pg := uint8(int(g) * int(a) / 255)
	pb := uint8(int(b) * int(a) / 255)

	var raw bytes.Buffer
	for y := 0; y < h; y++ {
		raw.WriteByte(0)
		for x := 0; x < w; x++ {
			raw.Write([]byte{pb, pg, pr, a})
		}
	}

	var idat bytes.Buffer
	fw, _ := flate.NewWriter(&idat, flate.DefaultCompression)
	_, _ = fw.Write(raw.Bytes())
	_ = fw.Close()

	out.Write(makeChunk("IDAT", idat.Bytes()))
	out.Write(makeChunk("IEND", nil))
	return out.Bytes()
}

func TestDecodeCgBIPNG(t *testing.T) {
	cgbi := buildTestCgBIPNG(32, 32, 220, 40, 20, 255)
	// Standard png.Decode fails on CgBI
	if _, err := png.Decode(bytes.NewReader(cgbi)); err == nil {
		t.Fatal("expected standard png.Decode to fail on CgBI PNG")
	}

	img, err := DecodePNG(cgbi)
	if err != nil {
		t.Fatalf("DecodePNG failed: %v", err)
	}
	if img.Bounds().Dx() != 32 || img.Bounds().Dy() != 32 {
		t.Fatalf("unexpected bounds: %v", img.Bounds())
	}
	c := color.NRGBAModel.Convert(img.At(10, 10)).(color.NRGBA)
	if c.R != 220 || c.G != 40 || c.B != 20 || c.A != 255 {
		t.Fatalf("unexpected pixel color: got %+v, want R=220 G=40 B=20 A=255", c)
	}
}

func TestParseFile(t *testing.T) {
	tmpDir := t.TempDir()
	ipaPath := filepath.Join(tmpDir, "demo.ipa")

	f, err := os.Create(ipaPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)

	plistBytes, err := plist.Marshal(map[string]any{
		"CFBundleDisplayName":        "测试应用",
		"CFBundleIdentifier":         "com.example.demo",
		"CFBundleShortVersionString": "2.1.0",
		"CFBundleVersion":            "108",
	}, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}

	pw, _ := zw.Create("Payload/Demo.app/Info.plist")
	_, _ = pw.Write(plistBytes)

	smallIcon := image.NewRGBA(image.Rect(0, 0, 60, 60))
	var smallBuf bytes.Buffer
	_ = png.Encode(&smallBuf, smallIcon)
	sw, _ := zw.Create("Payload/Demo.app/AppIcon60x60@2x.png")
	_, _ = sw.Write(smallBuf.Bytes())

	largeCgBI := buildTestCgBIPNG(180, 180, 10, 130, 250, 255)
	lw, _ := zw.Create("Payload/Demo.app/AppIcon60x60@3x.png")
	_, _ = lw.Write(largeCgBI)

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	meta, err := ParseFile(ipaPath)
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
	}
	if meta.Name != "测试应用" || meta.BundleID != "com.example.demo" || meta.Version != "2.1.0" || meta.Build != "108" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	decodedIcon, err := png.Decode(bytes.NewReader(meta.IconPNG))
	if err != nil {
		t.Fatalf("extracted icon is not valid standard PNG: %v", err)
	}
	if decodedIcon.Bounds().Dx() != 180 || decodedIcon.Bounds().Dy() != 180 {
		t.Fatalf("expected largest 180x180 icon, got %v", decodedIcon.Bounds())
	}
}
