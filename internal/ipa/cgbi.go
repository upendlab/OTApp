package ipa

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
)

var pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// DecodePNG decodes both standard PNG and Apple CgBI-encoded PNG files into an image.Image.
func DecodePNG(data []byte) (image.Image, error) {
	if len(data) < 8 || !bytes.Equal(data[:8], pngSignature) {
		return nil, errors.New("not a PNG file")
	}

	isCgBI, err := hasCgBIChunk(data)
	if err != nil {
		return nil, err
	}
	if !isCgBI {
		return png.Decode(bytes.NewReader(data))
	}
	return decodeCgBI(data)
}

func hasCgBIChunk(data []byte) (bool, error) {
	pos := 8
	for pos+12 <= len(data) {
		length := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		chunkType := string(data[pos+4 : pos+8])
		if chunkType == "CgBI" {
			return true, nil
		}
		if chunkType == "IHDR" || chunkType == "IDAT" {
			return false, nil
		}
		pos += 12 + length
	}
	return false, errors.New("invalid PNG chunk stream")
}

func decodeCgBI(data []byte) (image.Image, error) {
	var (
		width     int
		height    int
		bitDepth  byte
		colorType byte
		interlace byte
		hasIHDR   bool
		idatBuf   bytes.Buffer
	)

	pos := 8
	for pos+12 <= len(data) {
		length := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		if length < 0 || pos+12+length > len(data) {
			return nil, errors.New("truncated PNG chunk")
		}
		chunkType := string(data[pos+4 : pos+8])
		chunkData := data[pos+8 : pos+8+length]

		switch chunkType {
		case "IHDR":
			if len(chunkData) < 13 {
				return nil, errors.New("invalid IHDR chunk")
			}
			width = int(binary.BigEndian.Uint32(chunkData[0:4]))
			height = int(binary.BigEndian.Uint32(chunkData[4:8]))
			bitDepth = chunkData[8]
			colorType = chunkData[9]
			interlace = chunkData[12]
			hasIHDR = true
		case "IDAT":
			idatBuf.Write(chunkData)
		case "IEND":
			pos = len(data)
			continue
		}
		pos += 12 + length
	}

	if !hasIHDR || width <= 0 || height <= 0 {
		return nil, errors.New("missing or invalid IHDR")
	}
	if bitDepth != 8 || interlace != 0 {
		return nil, fmt.Errorf("unsupported CgBI format (bitDepth=%d interlace=%d)", bitDepth, interlace)
	}

	var bpp int
	switch colorType {
	case 6: // BGRA premultiplied
		bpp = 4
	case 2: // BGR
		bpp = 3
	default:
		return nil, fmt.Errorf("unsupported CgBI colorType=%d", colorType)
	}

	zr := flate.NewReader(bytes.NewReader(idatBuf.Bytes()))
	defer zr.Close()
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("deflate CgBI IDAT: %w", err)
	}

	stride := width * bpp
	expected := height * (1 + stride)
	if len(raw) < expected {
		return nil, fmt.Errorf("CgBI decompressed data too short: got %d, want %d", len(raw), expected)
	}

	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	prevRow := make([]byte, stride)
	curRow := make([]byte, stride)

	for y := 0; y < height; y++ {
		rowStart := y * (1 + stride)
		filter := raw[rowStart]
		scanline := raw[rowStart+1 : rowStart+1+stride]

		if err := unfilterScanline(filter, scanline, prevRow, curRow, bpp); err != nil {
			return nil, fmt.Errorf("row %d: %w", y, err)
		}

		for x := 0; x < width; x++ {
			off := x * bpp
			b := curRow[off]
			g := curRow[off+1]
			r := curRow[off+2]
			a := byte(255)
			if bpp == 4 {
				a = curRow[off+3]
				if a == 0 {
					r, g, b = 0, 0, 0
				} else if a < 255 {
					r = clampByte(int(r) * 255 / int(a))
					g = clampByte(int(g) * 255 / int(a))
					b = clampByte(int(b) * 255 / int(a))
				}
			}
			img.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: a})
		}

		copy(prevRow, curRow)
	}

	return img, nil
}

func unfilterScanline(filter byte, src, prev, dst []byte, bpp int) error {
	switch filter {
	case 0: // None
		copy(dst, src)
	case 1: // Sub
		for i := range src {
			var left byte
			if i >= bpp {
				left = dst[i-bpp]
			}
			dst[i] = src[i] + left
		}
	case 2: // Up
		for i := range src {
			dst[i] = src[i] + prev[i]
		}
	case 3: // Average
		for i := range src {
			var left int
			if i >= bpp {
				left = int(dst[i-bpp])
			}
			up := int(prev[i])
			dst[i] = src[i] + byte((left+up)/2)
		}
	case 4: // Paeth
		for i := range src {
			var left, upLeft int
			if i >= bpp {
				left = int(dst[i-bpp])
				upLeft = int(prev[i-bpp])
			}
			up := int(prev[i])
			dst[i] = src[i] + paethPredictor(left, up, upLeft)
		}
	default:
		return fmt.Errorf("unknown PNG filter %d", filter)
	}
	return nil
}

func paethPredictor(a, b, c int) byte {
	p := a + b - c
	pa := absInt(p - a)
	pb := absInt(p - b)
	pc := absInt(p - c)
	if pa <= pb && pa <= pc {
		return byte(a)
	}
	if pb <= pc {
		return byte(b)
	}
	return byte(c)
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func clampByte(v int) byte {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return byte(v)
}
