package qrcode

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"sync"

	"github.com/golang/freetype/truetype"
	"github.com/skip2/go-qrcode"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

var (
	fontOnce    sync.Once
	boldFont    *truetype.Font
	regularFont *truetype.Font
	fontLoadErr error
)

// InitFonts parses the embedded TTF fonts once at startup.
func InitFonts(regularTTF, boldTTF []byte) error {
	fontOnce.Do(func() {
		regularFont, fontLoadErr = truetype.Parse(regularTTF)
		if fontLoadErr != nil {
			fontLoadErr = fmt.Errorf("parse regular font: %w", fontLoadErr)
			return
		}
		boldFont, fontLoadErr = truetype.Parse(boldTTF)
		if fontLoadErr != nil {
			fontLoadErr = fmt.Errorf("parse bold font: %w", fontLoadErr)
			return
		}
	})
	return fontLoadErr
}

// GeneratePoster renders a 500x580 PNG QR poster:
// - Top 500x500: Level-H QR code with centered rounded-rect app icon + white border
// - Bottom 80px: pure white bar with centered bold app name and version/build subtitle
func GeneratePoster(urlStr, appName, version, build string, iconPNG []byte) ([]byte, error) {
	const (
		qrSize       = 500
		bottomHeight = 80
		totalWidth   = qrSize
		totalHeight  = qrSize + bottomHeight
	)

	qr, err := qrcode.New(urlStr, qrcode.Highest)
	if err != nil {
		return nil, fmt.Errorf("create qr: %w", err)
	}
	qr.DisableBorder = false
	qrImg := qr.Image(qrSize)

	canvas := image.NewRGBA(image.Rect(0, 0, totalWidth, totalHeight))
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(canvas, image.Rect(0, 0, qrSize, qrSize), qrImg, qrImg.Bounds().Min, draw.Src)

	if len(iconPNG) > 0 {
		if iconImg, err := png.Decode(bytes.NewReader(iconPNG)); err == nil {
			drawCenterLogo(canvas, qrSize, iconImg)
		}
	}

	drawBottomCaption(canvas, qrSize, totalWidth, bottomHeight, appName, version, build)

	var out bytes.Buffer
	if err := png.Encode(&out, canvas); err != nil {
		return nil, fmt.Errorf("encode qr poster png: %w", err)
	}
	return out.Bytes(), nil
}

// drawCenterLogo draws a rounded-rectangle icon with white border in the center of the QR code (~18% area).
func drawCenterLogo(canvas *image.RGBA, qrSize int, iconImg image.Image) {
	// Outer white badge is ~42% of QR side length (~17.6% of total QR area, safe under 30% Level-H ECC)
	badgeSize := int(math.Round(float64(qrSize) * 0.40))
	border := 10
	logoSize := badgeSize - border*2
	if logoSize <= 0 {
		return
	}

	scaled := image.NewRGBA(image.Rect(0, 0, logoSize, logoSize))
	xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), iconImg, iconImg.Bounds(), xdraw.Over, nil)

	badgeX := (qrSize - badgeSize) / 2
	badgeY := (qrSize - badgeSize) / 2
	badgeRadius := float64(badgeSize) * 0.22
	drawRoundedRect(canvas, image.Rect(badgeX, badgeY, badgeX+badgeSize, badgeY+badgeSize), badgeRadius, color.White)

	logoX := badgeX + border
	logoY := badgeY + border
	logoRadius := float64(logoSize) * 0.20
	drawRoundedImage(canvas, image.Rect(logoX, logoY, logoX+logoSize, logoY+logoSize), scaled, logoRadius)
}

func drawRoundedRect(dst *image.RGBA, rect image.Rectangle, radius float64, c color.Color) {
	r, g, b, a := c.RGBA()
	col := color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)}
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			alpha := roundedRectCoverage(float64(x-rect.Min.X)+0.5, float64(y-rect.Min.Y)+0.5, float64(rect.Dx()), float64(rect.Dy()), radius)
			if alpha <= 0 {
				continue
			}
			if alpha >= 1 {
				dst.Set(x, y, col)
			} else {
				blendPixel(dst, x, y, color.NRGBA{
					R: uint8(col.R >> 8),
					G: uint8(col.G >> 8),
					B: uint8(col.B >> 8),
					A: uint8(math.Round(float64(col.A>>8) * alpha)),
				})
			}
		}
	}
}

func drawRoundedImage(dst *image.RGBA, rect image.Rectangle, src *image.RGBA, radius float64) {
	w := float64(rect.Dx())
	h := float64(rect.Dy())
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			alpha := roundedRectCoverage(float64(x-rect.Min.X)+0.5, float64(y-rect.Min.Y)+0.5, w, h, radius)
			if alpha <= 0 {
				continue
			}
			sc := src.RGBAAt(x-rect.Min.X, y-rect.Min.Y)
			if sc.A == 0 {
				continue
			}
			a := uint8(math.Round(float64(sc.A) * alpha))
			blendPixel(dst, x, y, color.NRGBA{R: sc.R, G: sc.G, B: sc.B, A: a})
		}
	}
}

func roundedRectCoverage(px, py, w, h, r float64) float64 {
	// Signed distance from rounded box with anti-aliased 1px edge
	cx := math.Max(r, math.Min(px, w-r))
	cy := math.Max(r, math.Min(py, h-r))
	if px >= r && px <= w-r || py >= r && py <= h-r {
		dx := math.Min(px, w-px)
		dy := math.Min(py, h-py)
		d := math.Min(dx, dy)
		if d >= 0.5 {
			return 1
		}
		return math.Max(0, math.Min(1, d+0.5))
	}
	dist := math.Hypot(px-cx, py-cy) - r
	if dist <= -0.5 {
		return 1
	}
	if dist >= 0.5 {
		return 0
	}
	return 0.5 - dist
}

func blendPixel(dst *image.RGBA, x, y int, src color.NRGBA) {
	if src.A == 255 {
		dst.SetRGBA(x, y, color.RGBA{R: src.R, G: src.G, B: src.B, A: 255})
		return
	}
	bg := dst.RGBAAt(x, y)
	sa := float64(src.A) / 255.0
	inv := 1.0 - sa
	dst.SetRGBA(x, y, color.RGBA{
		R: uint8(math.Round(float64(src.R)*sa + float64(bg.R)*inv)),
		G: uint8(math.Round(float64(src.G)*sa + float64(bg.G)*inv)),
		B: uint8(math.Round(float64(src.B)*sa + float64(bg.B)*inv)),
		A: 255,
	})
}

func drawBottomCaption(canvas *image.RGBA, topOffset, width, bottomHeight int, appName, version, build string) {
	if boldFont == nil || regularFont == nil {
		return
	}

	maxTextWidth := fixed.I(width - 48)

	// Fit app name font size down from 24pt to 16pt if needed, then truncate with "..."
	var nameFace font.Face
	titleSize := 24.0
	for size := 24.0; size >= 16.0; size -= 2.0 {
		face := truetype.NewFace(boldFont, &truetype.Options{Size: size, DPI: 72, Hinting: font.HintingFull})
		if font.MeasureString(face, appName) <= maxTextWidth {
			nameFace = face
			titleSize = size
			break
		}
		_ = face.Close()
	}
	if nameFace == nil {
		nameFace = truetype.NewFace(boldFont, &truetype.Options{Size: 16.0, DPI: 72, Hinting: font.HintingFull})
		titleSize = 16.0
		appName = truncateText(nameFace, appName, maxTextWidth)
	}
	defer nameFace.Close()

	subFace := truetype.NewFace(regularFont, &truetype.Options{Size: 15, DPI: 72, Hinting: font.HintingFull})
	defer subFace.Close()

	subText := fmt.Sprintf("v%s (%s)", version, build)
	if build == "" {
		subText = "v" + version
	}
	subText = truncateText(subFace, subText, maxTextWidth)

	titleW := font.MeasureString(nameFace, appName).Round()
	subW := font.MeasureString(subFace, subText).Round()

	titleY := topOffset + 32 + int((24-titleSize)/2)
	subY := topOffset + 62

	titleDrawer := &font.Drawer{
		Dst:  canvas,
		Src:  image.NewUniform(color.RGBA{R: 17, G: 24, B: 39, A: 255}),
		Face: nameFace,
		Dot:  fixed.P((width-titleW)/2, titleY),
	}
	titleDrawer.DrawString(appName)

	subDrawer := &font.Drawer{
		Dst:  canvas,
		Src:  image.NewUniform(color.RGBA{R: 107, G: 114, B: 128, A: 255}),
		Face: subFace,
		Dot:  fixed.P((width-subW)/2, subY),
	}
	subDrawer.DrawString(subText)
}

func truncateText(face font.Face, text string, maxWidth fixed.Int26_6) string {
	if font.MeasureString(face, text) <= maxWidth {
		return text
	}
	runes := []rune(text)
	for len(runes) > 1 {
		runes = runes[:len(runes)-1]
		candidate := string(runes) + "..."
		if font.MeasureString(face, candidate) <= maxWidth {
			return candidate
		}
	}
	return "..."
}
