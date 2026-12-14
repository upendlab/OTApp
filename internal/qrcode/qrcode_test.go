package qrcode

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestGeneratePoster(t *testing.T) {
	reg, err := os.ReadFile(filepath.Join("..", "..", "assets", "NotoSansSC-Regular.ttf"))
	if err != nil {
		t.Fatalf("read regular font: %v", err)
	}
	bold, err := os.ReadFile(filepath.Join("..", "..", "assets", "NotoSansSC-Bold.ttf"))
	if err != nil {
		t.Fatalf("read bold font: %v", err)
	}
	if err := InitFonts(reg, bold); err != nil {
		t.Fatalf("InitFonts: %v", err)
	}

	icon := image.NewRGBA(image.Rect(0, 0, 120, 120))
	draw.Draw(icon, icon.Bounds(), image.NewUniform(color.RGBA{R: 37, G: 99, B: 235, A: 255}), image.Point{}, draw.Src)
	var iconBuf bytes.Buffer
	_ = png.Encode(&iconBuf, icon)

	posterBytes, err := GeneratePoster("https://ota.example.com/s/a8x9k2", "星辰测试版 App", "1.2.0", "45", iconBuf.Bytes())
	if err != nil {
		t.Fatalf("GeneratePoster: %v", err)
	}

	img, err := png.Decode(bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("decode poster PNG: %v", err)
	}
	if img.Bounds().Dx() != 500 || img.Bounds().Dy() != 580 {
		t.Fatalf("unexpected poster dimensions: %v", img.Bounds())
	}
}
