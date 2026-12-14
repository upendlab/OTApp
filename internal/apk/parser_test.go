package apk

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"
)

func encodeUTF16StringPool(strs []string) []byte {
	var strData bytes.Buffer
	offsets := make([]uint32, len(strs))
	for i, s := range strs {
		offsets[i] = uint32(strData.Len())
		u16 := utf16.Encode([]rune(s))
		_ = binary.Write(&strData, binary.LittleEndian, uint16(len(u16)))
		for _, c := range u16 {
			_ = binary.Write(&strData, binary.LittleEndian, c)
		}
		_ = binary.Write(&strData, binary.LittleEndian, uint16(0))
	}
	for strData.Len()%4 != 0 {
		strData.WriteByte(0)
	}

	stringsStart := 28 + len(strs)*4
	chunkSize := stringsStart + strData.Len()

	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint16(chunkStringPool))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(28))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(chunkSize))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(strs)))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0)) // styleCount
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0)) // UTF-16 flags
	_ = binary.Write(&buf, binary.LittleEndian, uint32(stringsStart))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0)) // stylesStart
	for _, off := range offsets {
		_ = binary.Write(&buf, binary.LittleEndian, off)
	}
	buf.Write(strData.Bytes())
	return buf.Bytes()
}

type testAttr struct {
	nameIdx  int32
	rawIdx   int32
	dataType uint8
	data     uint32
}

func encodeStartElement(nameIdx int32, attrs []testAttr) []byte {
	headerSize := uint16(16)
	attrStart := uint16(20)
	attrSize := uint16(20)
	chunkSize := 36 + len(attrs)*20

	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint16(chunkXMLStartElement))
	_ = binary.Write(&buf, binary.LittleEndian, headerSize)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(chunkSize))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(1)) // lineNumber
	_ = binary.Write(&buf, binary.LittleEndian, int32(-1))
	_ = binary.Write(&buf, binary.LittleEndian, int32(-1)) // ns
	_ = binary.Write(&buf, binary.LittleEndian, nameIdx)
	_ = binary.Write(&buf, binary.LittleEndian, attrStart)
	_ = binary.Write(&buf, binary.LittleEndian, attrSize)
	_ = binary.Write(&buf, binary.LittleEndian, uint16(len(attrs)))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // idIndex
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // classIndex
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // styleIndex

	for _, a := range attrs {
		_ = binary.Write(&buf, binary.LittleEndian, int32(-1)) // ns
		_ = binary.Write(&buf, binary.LittleEndian, a.nameIdx)
		_ = binary.Write(&buf, binary.LittleEndian, a.rawIdx)
		_ = binary.Write(&buf, binary.LittleEndian, uint16(8)) // value size
		buf.WriteByte(0)
		buf.WriteByte(a.dataType)
		_ = binary.Write(&buf, binary.LittleEndian, a.data)
	}
	return buf.Bytes()
}

func buildTestManifest() []byte {
	// Strings:
	// 0: manifest
	// 1: package
	// 2: com.example.android
	// 3: versionCode
	// 4: versionName
	// 5: 2.4.0
	// 6: application
	// 7: label
	// 8: icon
	strs := []string{
		"manifest",
		"package",
		"com.example.android",
		"versionCode",
		"versionName",
		"2.4.0",
		"application",
		"label",
		"icon",
	}

	pool := encodeUTF16StringPool(strs)

	// Resource map aligned with string pool indices
	var resMap bytes.Buffer
	resMapIDs := []uint32{0, 0, 0, attrResVersionCode, attrResVersionName, 0, 0, attrResLabel, attrResIcon}
	_ = binary.Write(&resMap, binary.LittleEndian, uint16(chunkXMLResourceMap))
	_ = binary.Write(&resMap, binary.LittleEndian, uint16(8))
	_ = binary.Write(&resMap, binary.LittleEndian, uint32(8+len(resMapIDs)*4))
	for _, id := range resMapIDs {
		_ = binary.Write(&resMap, binary.LittleEndian, id)
	}

	manifestElem := encodeStartElement(0, []testAttr{
		{nameIdx: 1, rawIdx: 2, dataType: typeString, data: 2},
		{nameIdx: 3, rawIdx: -1, dataType: typeIntDec, data: 240},
		{nameIdx: 4, rawIdx: 5, dataType: typeString, data: 5},
	})

	appElem := encodeStartElement(6, []testAttr{
		{nameIdx: 7, rawIdx: -1, dataType: typeReference, data: 0x7f010000},
		{nameIdx: 8, rawIdx: -1, dataType: typeReference, data: 0x7f020000},
	})

	totalSize := 8 + len(pool) + resMap.Len() + len(manifestElem) + len(appElem)
	var out bytes.Buffer
	_ = binary.Write(&out, binary.LittleEndian, uint16(chunkXML))
	_ = binary.Write(&out, binary.LittleEndian, uint16(8))
	_ = binary.Write(&out, binary.LittleEndian, uint32(totalSize))
	out.Write(pool)
	out.Write(resMap.Bytes())
	out.Write(manifestElem)
	out.Write(appElem)
	return out.Bytes()
}

func buildTestARSC() []byte {
	// Global strings:
	// 0: "测试安卓App"
	// 1: "res/mipmap-xxhdpi/ic_launcher.png"
	globalPool := encodeUTF16StringPool([]string{
		"测试安卓App",
		"res/mipmap-xxhdpi/ic_launcher.png",
	})

	buildTypeChunk := func(typeID uint8, strIdx uint32) []byte {
		headerSize := uint16(40)
		entriesStart := int(headerSize) + 4
		entrySize := 16 // 8-byte entry + 8-byte Res_value
		chunkSize := entriesStart + entrySize

		var buf bytes.Buffer
		_ = binary.Write(&buf, binary.LittleEndian, uint16(chunkTableType))
		_ = binary.Write(&buf, binary.LittleEndian, headerSize)
		_ = binary.Write(&buf, binary.LittleEndian, uint32(chunkSize))
		buf.WriteByte(typeID)
		buf.WriteByte(0)
		_ = binary.Write(&buf, binary.LittleEndian, uint16(0))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(1)) // entryCount
		_ = binary.Write(&buf, binary.LittleEndian, uint32(entriesStart))
		// ResTable_config (20 bytes zeroed = default config)
		buf.Write(make([]byte, 20))
		// entry offset 0
		_ = binary.Write(&buf, binary.LittleEndian, uint32(0))
		// ResTable_entry (8 bytes)
		_ = binary.Write(&buf, binary.LittleEndian, uint16(8)) // size
		_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // flags
		_ = binary.Write(&buf, binary.LittleEndian, uint32(0)) // key
		// Res_value (8 bytes)
		_ = binary.Write(&buf, binary.LittleEndian, uint16(8))
		buf.WriteByte(0)
		buf.WriteByte(typeString)
		_ = binary.Write(&buf, binary.LittleEndian, strIdx)
		return buf.Bytes()
	}

	type1 := buildTypeChunk(1, 0) // 0x7f010000 -> "测试安卓App"
	type2 := buildTypeChunk(2, 1) // 0x7f020000 -> "res/mipmap-xxhdpi/ic_launcher.png"

	pkgHeaderSize := uint16(288)
	pkgSize := int(pkgHeaderSize) + len(type1) + len(type2)
	var pkg bytes.Buffer
	_ = binary.Write(&pkg, binary.LittleEndian, uint16(chunkTablePackage))
	_ = binary.Write(&pkg, binary.LittleEndian, pkgHeaderSize)
	_ = binary.Write(&pkg, binary.LittleEndian, uint32(pkgSize))
	_ = binary.Write(&pkg, binary.LittleEndian, uint32(0x7f))
	pkg.Write(make([]byte, int(pkgHeaderSize)-12))
	pkg.Write(type1)
	pkg.Write(type2)

	totalSize := 12 + len(globalPool) + pkg.Len()
	var table bytes.Buffer
	_ = binary.Write(&table, binary.LittleEndian, uint16(chunkTable))
	_ = binary.Write(&table, binary.LittleEndian, uint16(12))
	_ = binary.Write(&table, binary.LittleEndian, uint32(totalSize))
	_ = binary.Write(&table, binary.LittleEndian, uint32(1)) // packageCount
	table.Write(globalPool)
	table.Write(pkg.Bytes())
	return table.Bytes()
}

func TestParseFile(t *testing.T) {
	tmpDir := t.TempDir()
	apkPath := filepath.Join(tmpDir, "demo.apk")

	f, err := os.Create(apkPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)

	mw, _ := zw.Create("AndroidManifest.xml")
	_, _ = mw.Write(buildTestManifest())

	rw, _ := zw.Create("resources.arsc")
	_, _ = rw.Write(buildTestARSC())

	icon := image.NewRGBA(image.Rect(0, 0, 144, 144))
	for y := 0; y < 144; y++ {
		for x := 0; x < 144; x++ {
			icon.Set(x, y, color.RGBA{R: 21, G: 128, B: 61, A: 255})
		}
	}
	var iconBuf bytes.Buffer
	_ = png.Encode(&iconBuf, icon)
	iw, _ := zw.Create("res/mipmap-xxhdpi/ic_launcher.png")
	_, _ = iw.Write(iconBuf.Bytes())

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	meta, err := ParseFile(apkPath, "demo.apk")
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
	}
	if meta.Name != "测试安卓App" || meta.PackageName != "com.example.android" || meta.Version != "2.4.0" || meta.Build != "240" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	img, err := png.Decode(bytes.NewReader(meta.IconPNG))
	if err != nil {
		t.Fatalf("invalid icon PNG: %v", err)
	}
	if img.Bounds().Dx() != 144 || img.Bounds().Dy() != 144 {
		t.Fatalf("unexpected icon dimensions: %v", img.Bounds())
	}
}
