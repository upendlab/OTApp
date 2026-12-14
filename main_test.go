package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"howett.net/plist"
	"otapp/internal/apple"
	"otapp/internal/config"
	"otapp/internal/db"
	"otapp/internal/handler"
	"otapp/internal/qrcode"
	"otapp/internal/signer"
)

func decodeAPIData(reader io.Reader, target any) error {
	var response struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(reader).Decode(&response); err != nil {
		return err
	}
	return json.Unmarshal(response.Data, target)
}

func downloadFromMarkup(t *testing.T, markup, suffix string) string {
	t.Helper()
	pattern := regexp.MustCompile(`(?:https?://[^<" ]+)?/download/[^<" ]+\.` + suffix + `\?[^<" ]+`)
	match := pattern.FindString(markup)
	if match == "" {
		t.Fatalf("signed download URL not found")
	}
	u, err := url.Parse(html.UnescapeString(match))
	if err != nil {
		t.Fatal(err)
	}
	return u.RequestURI()
}

func buildDummyPNG(t *testing.T) []byte {
	t.Helper()
	icon := image.NewRGBA(image.Rect(0, 0, 120, 120))
	draw.Draw(icon, icon.Bounds(), image.NewUniform(color.RGBA{R: 16, G: 185, B: 129, A: 255}), image.Point{}, draw.Src)
	var iconBuf bytes.Buffer
	if err := png.Encode(&iconBuf, icon); err != nil {
		t.Fatal(err)
	}
	return iconBuf.Bytes()
}

func buildDummyIPA(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	plistBytes, err := plist.Marshal(map[string]any{
		"CFBundleDisplayName":        "极速测试App",
		"CFBundleIdentifier":         "com.example.speedtest",
		"CFBundleShortVersionString": "3.0.1",
		"CFBundleVersion":            "99",
	}, plist.XMLFormat)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := zw.Create("Payload/Speed.app/Info.plist")
	_, _ = pw.Write(plistBytes)

	iw, _ := zw.Create("Payload/Speed.app/AppIcon60x60@2x.png")
	_, _ = iw.Write(buildDummyPNG(t))

	_ = zw.Close()
	return buf.Bytes()
}

func TestEndToEndMultiAppFlow(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	cfg, err := config.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) {
		c.Server.Domain = "https://dist.example.com"
		c.Server.AdminUsername = "test-admin"
		c.Server.AdminPassword = "secret123"
		c.Server.SessionSecret = "fixedtestsecret"
	})
	if err := qrcode.InitFonts(regularFontTTF, boldFontTTF); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	sigMgr := signer.NewManager(cfg, store, apple.NewClient(cfg))
	srvHandler, err := handler.NewServer(cfg, store, sigMgr, webFS)
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srvHandler)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Admin auth required
	resp, err := client.Get(ts.URL + "/api/admin/apps")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 before login, got %d", resp.StatusCode)
	}

	// 2. Login
	loginResp, err := client.Post(ts.URL+"/api/admin/login", "application/json", strings.NewReader(`{"username":"test-admin","password":"secret123"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 login, got %d", loginResp.StatusCode)
	}

	// 3. Upload IPA
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("ipa", "speed.ipa")
	_, _ = fw.Write(buildDummyIPA(t))
	_ = mw.Close()

	upReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/admin/apps", &body)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upResp, err := client.Do(upReq)
	if err != nil {
		t.Fatal(err)
	}
	defer upResp.Body.Close()
	if upResp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(upResp.Body)
		t.Fatalf("expected 201 upload, got %d: %s", upResp.StatusCode, string(raw))
	}

	var created struct {
		App db.App `json:"app"`
	}
	if err := decodeAPIData(upResp.Body, &created); err != nil {
		t.Fatal(err)
	}
	shortID := created.App.ID
	if len(shortID) != 6 || created.App.Name != "极速测试App" {
		t.Fatalf("unexpected created app: %+v", created.App)
	}

	// 4. Landing page & QR poster
	landResp, err := client.Get(ts.URL + "/s/ios/" + shortID)
	if err != nil {
		t.Fatal(err)
	}
	landHTML, _ := io.ReadAll(landResp.Body)
	_ = landResp.Body.Close()
	if landResp.StatusCode != http.StatusOK || !strings.Contains(string(landHTML), "极速测试App") {
		t.Fatalf("landing page check failed: status=%d", landResp.StatusCode)
	}

	qrResp, err := client.Get(ts.URL + "/api/qrcode/" + shortID + "?download=1")
	if err != nil {
		t.Fatal(err)
	}
	qrBytes, _ := io.ReadAll(qrResp.Body)
	_ = qrResp.Body.Close()
	if qrResp.StatusCode != http.StatusOK || !strings.Contains(qrResp.Header.Get("Content-Disposition"), "qrcode_"+shortID+".png") {
		t.Fatalf("QR download check failed: status=%d cd=%q", qrResp.StatusCode, qrResp.Header.Get("Content-Disposition"))
	}
	qrImg, err := png.Decode(bytes.NewReader(qrBytes))
	if err != nil || qrImg.Bounds().Dx() != 500 || qrImg.Bounds().Dy() != 580 {
		t.Fatalf("QR poster invalid PNG: %v", err)
	}

	// 5. Mobileconfig & Callback 301
	mcResp, err := client.Get(ts.URL + "/udid.mobileconfig?app=" + shortID)
	if err != nil {
		t.Fatal(err)
	}
	mcBody, _ := io.ReadAll(mcResp.Body)
	_ = mcResp.Body.Close()
	if mcResp.StatusCode != http.StatusOK || !strings.Contains(string(mcBody), "/callback?app="+shortID) {
		t.Fatalf("mobileconfig check failed: status=%d", mcResp.StatusCode)
	}

	cbPayload := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>UDID</key><string>00008130-TESTUDID01</string><key>PRODUCT</key><string>iPhone16,2</string><key>VERSION</key><string>18.0</string></dict></plist>`
	cbResp, err := client.Post(ts.URL+"/callback?app="+shortID, "application/pkcs7-signature", strings.NewReader(cbPayload))
	if err != nil {
		t.Fatal(err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("expected 301 from callback, got %d", cbResp.StatusCode)
	}
	loc := cbResp.Header.Get("Location")
	if !strings.Contains(loc, "/s/ios/"+shortID+"?udid=00008130-TESTUDID01") {
		t.Fatalf("unexpected 301 Location: %s", loc)
	}

	// 6. Simulate cached signed IPA ready -> status + manifest + download
	signedFile := sigMgr.SignedIPAPath(shortID, created.App.ActiveReleaseID, "00008130-TESTUDID01")
	if err := os.MkdirAll(filepath.Dir(signedFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(signedFile, []byte("signed-ipa-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	stResp, err := client.Get(ts.URL + "/api/status?app=" + shortID + "&udid=00008130-TESTUDID01")
	if err != nil {
		t.Fatal(err)
	}
	var stJSON map[string]string
	_ = decodeAPIData(stResp.Body, &stJSON)
	_ = stResp.Body.Close()
	if stJSON["status"] != "ready" || !strings.Contains(stJSON["manifest_url"], "/manifest/"+shortID+"_00008130-TESTUDID01.plist") {
		t.Fatalf("unexpected status JSON: %+v", stJSON)
	}

	manResp, err := client.Get(ts.URL + "/manifest/" + shortID + "_00008130-TESTUDID01.plist")
	if err != nil {
		t.Fatal(err)
	}
	manXML, _ := io.ReadAll(manResp.Body)
	_ = manResp.Body.Close()
	if manResp.StatusCode != http.StatusOK || !strings.Contains(string(manXML), "/download/"+shortID+"_00008130-TESTUDID01.ipa") {
		t.Fatalf("manifest check failed: %d %s", manResp.StatusCode, string(manXML))
	}

	dlResp, err := client.Get(ts.URL + downloadFromMarkup(t, string(manXML), "ipa"))
	if err != nil {
		t.Fatal(err)
	}
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("download failed: %d", dlResp.StatusCode)
	}

	// 7. Disable app -> landing returns 410
	patchReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/admin/apps/"+shortID+"/status", strings.NewReader(`{"status":0}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := client.Do(patchReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = patchResp.Body.Close()

	disResp, err := client.Get(ts.URL + "/s/" + shortID)
	if err != nil {
		t.Fatal(err)
	}
	_ = disResp.Body.Close()
	if disResp.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 for disabled app, got %d", disResp.StatusCode)
	}

	// 8. Delete app -> files cleaned
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/admin/apps/"+shortID, nil)
	delResp, err := client.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delResp.StatusCode)
	}
	// Verify per-app+release directories were created and deleted cleanly
	relIDStr := strconv.FormatInt(created.App.ActiveReleaseID, 10)
	if !strings.Contains(created.App.IPAPath, filepath.Join("raw_ipa", shortID, relIDStr, "v3.0.1_b99.ipa")) {
		t.Fatalf("expected raw_ipa/{id}/{rel_id}/v3.0.1_b99.ipa path, got %s", created.App.IPAPath)
	}
	if !strings.Contains(created.App.IconPath, filepath.Join("icons", shortID, relIDStr, "icon.png")) {
		t.Fatalf("expected icons/{id}/{rel_id}/icon.png path, got %s", created.App.IconPath)
	}
	if _, err := os.Stat(signedFile); !os.IsNotExist(err) {
		t.Fatalf("expected signed cache file to be deleted")
	}
	if _, err := os.Stat(created.App.IPAPath); !os.IsNotExist(err) {
		t.Fatalf("expected raw IPA file to be deleted")
	}
	if _, err := os.Stat(cfg.AppRawIPADir(shortID)); !os.IsNotExist(err) {
		t.Fatalf("expected raw_ipa/{id} directory to be removed")
	}
	if _, err := os.Stat(cfg.AppIconsDir(shortID)); !os.IsNotExist(err) {
		t.Fatalf("expected icons/{id} directory to be removed")
	}
	if _, err := os.Stat(cfg.AppSignedIPADir(shortID)); !os.IsNotExist(err) {
		t.Fatalf("expected signed_ipa/{id} directory to be removed")
	}
}

func buildDummyAPK(t *testing.T) []byte {
	t.Helper()
	return buildVersionedDummyAPK(t, "1.5.2", 52)
}

func buildVersionedDummyAPK(t *testing.T, version string, build uint32) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	encodePool := func(strs []string) []byte {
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
		var p bytes.Buffer
		_ = binary.Write(&p, binary.LittleEndian, uint16(0x0001))
		_ = binary.Write(&p, binary.LittleEndian, uint16(28))
		_ = binary.Write(&p, binary.LittleEndian, uint32(stringsStart+strData.Len()))
		_ = binary.Write(&p, binary.LittleEndian, uint32(len(strs)))
		_ = binary.Write(&p, binary.LittleEndian, uint32(0))
		_ = binary.Write(&p, binary.LittleEndian, uint32(0))
		_ = binary.Write(&p, binary.LittleEndian, uint32(stringsStart))
		_ = binary.Write(&p, binary.LittleEndian, uint32(0))
		for _, off := range offsets {
			_ = binary.Write(&p, binary.LittleEndian, off)
		}
		p.Write(strData.Bytes())
		return p.Bytes()
	}

	strs := []string{
		"manifest",
		"package",
		"com.example.androidtest",
		"versionCode",
		"versionName",
		version,
		"application",
		"label",
		"安卓极速版",
	}
	pool := encodePool(strs)

	var resMap bytes.Buffer
	resIDs := []uint32{0, 0, 0, 0x0101021b, 0x0101021c, 0, 0, 0x01010001, 0}
	_ = binary.Write(&resMap, binary.LittleEndian, uint16(0x0180))
	_ = binary.Write(&resMap, binary.LittleEndian, uint16(8))
	_ = binary.Write(&resMap, binary.LittleEndian, uint32(8+len(resIDs)*4))
	for _, id := range resIDs {
		_ = binary.Write(&resMap, binary.LittleEndian, id)
	}

	writeElem := func(nameIdx int32, attrs [][4]uint32) []byte {
		var eb bytes.Buffer
		_ = binary.Write(&eb, binary.LittleEndian, uint16(0x0102))
		_ = binary.Write(&eb, binary.LittleEndian, uint16(16))
		_ = binary.Write(&eb, binary.LittleEndian, uint32(36+len(attrs)*20))
		_ = binary.Write(&eb, binary.LittleEndian, uint32(1))
		_ = binary.Write(&eb, binary.LittleEndian, int32(-1))
		_ = binary.Write(&eb, binary.LittleEndian, int32(-1))
		_ = binary.Write(&eb, binary.LittleEndian, nameIdx)
		_ = binary.Write(&eb, binary.LittleEndian, uint16(20))
		_ = binary.Write(&eb, binary.LittleEndian, uint16(20))
		_ = binary.Write(&eb, binary.LittleEndian, uint16(len(attrs)))
		_ = binary.Write(&eb, binary.LittleEndian, uint16(0))
		_ = binary.Write(&eb, binary.LittleEndian, uint16(0))
		_ = binary.Write(&eb, binary.LittleEndian, uint16(0))
		for _, a := range attrs {
			_ = binary.Write(&eb, binary.LittleEndian, int32(-1))
			_ = binary.Write(&eb, binary.LittleEndian, a[0])
			_ = binary.Write(&eb, binary.LittleEndian, int32(a[1]))
			_ = binary.Write(&eb, binary.LittleEndian, uint16(8))
			eb.WriteByte(0)
			eb.WriteByte(byte(a[2]))
			_ = binary.Write(&eb, binary.LittleEndian, a[3])
		}
		return eb.Bytes()
	}

	e1 := writeElem(0, [][4]uint32{
		{1, 2, 0x03, 2},
		{3, 0xffffffff, 0x10, build},
		{4, 5, 0x03, 5},
	})
	e2 := writeElem(6, [][4]uint32{
		{7, 8, 0x03, 8},
	})

	var mf bytes.Buffer
	_ = binary.Write(&mf, binary.LittleEndian, uint16(0x0003))
	_ = binary.Write(&mf, binary.LittleEndian, uint16(8))
	_ = binary.Write(&mf, binary.LittleEndian, uint32(8+len(pool)+resMap.Len()+len(e1)+len(e2)))
	mf.Write(pool)
	mf.Write(resMap.Bytes())
	mf.Write(e1)
	mf.Write(e2)

	mw, _ := zw.Create("AndroidManifest.xml")
	_, _ = mw.Write(mf.Bytes())

	icon := image.NewRGBA(image.Rect(0, 0, 96, 96))
	draw.Draw(icon, icon.Bounds(), image.NewUniform(color.RGBA{R: 21, G: 128, B: 61, A: 255}), image.Point{}, draw.Src)
	var iconBuf bytes.Buffer
	_ = png.Encode(&iconBuf, icon)
	iw, _ := zw.Create("res/mipmap-xxhdpi/ic_launcher.png")
	_, _ = iw.Write(iconBuf.Bytes())

	_ = zw.Close()
	return buf.Bytes()
}

func TestEndToEndAPKFlow(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	cfg, err := config.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) {
		c.Server.Domain = "https://dist.example.com"
		c.Server.AdminUsername = "test-admin"
		c.Server.AdminPassword = "secret123"
		c.Server.SessionSecret = "fixedtestsecret"
	})
	if err := qrcode.InitFonts(regularFontTTF, boldFontTTF); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	sigMgr := signer.NewManager(cfg, store, apple.NewClient(cfg))
	srvHandler, err := handler.NewServer(cfg, store, sigMgr, webFS)
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srvHandler)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	loginResp, err := client.Post(ts.URL+"/api/admin/login", "application/json", strings.NewReader(`{"username":"test-admin","password":"secret123"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 login, got %d", loginResp.StatusCode)
	}

	// Upload APK with release_notes
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("package", "app-release.apk")
	_, _ = fw.Write(buildDummyAPK(t))
	_ = mw.WriteField("release_notes", "新增 APK 分发支持")
	_ = mw.Close()

	upReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/admin/apps", &body)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upResp, err := client.Do(upReq)
	if err != nil {
		t.Fatal(err)
	}
	defer upResp.Body.Close()
	if upResp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(upResp.Body)
		t.Fatalf("expected 201 upload, got %d: %s", upResp.StatusCode, string(raw))
	}

	var created struct {
		App db.App `json:"app"`
	}
	if err := decodeAPIData(upResp.Body, &created); err != nil {
		t.Fatal(err)
	}
	if created.App.Platform != db.PlatformAndroid || created.App.Name != "安卓极速版" || created.App.BundleID != "com.example.androidtest" || created.App.Version != "1.5.2" || created.App.Build != "52" {
		t.Fatalf("unexpected APK metadata: %+v", created.App)
	}
	if created.App.ReleaseNotes != "新增 APK 分发支持" || created.App.FileSize <= 0 {
		t.Fatalf("expected release notes and file size, got %+v", created.App)
	}

	// Landing page renders APK download link & release notes
	landResp, err := client.Get(ts.URL + "/s/android/" + created.App.ID)
	if err != nil {
		t.Fatal(err)
	}
	landHTML, _ := io.ReadAll(landResp.Body)
	_ = landResp.Body.Close()
	if landResp.StatusCode != http.StatusOK || !strings.Contains(string(landHTML), "/download/"+created.App.ID+".apk") || !strings.Contains(string(landHTML), "新增 APK 分发支持") {
		t.Fatalf("APK landing check failed: status=%d", landResp.StatusCode)
	}

	legacyPage := httptest.NewRecorder()
	srvHandler.ServeHTTP(legacyPage, httptest.NewRequest(http.MethodGet, "/s/"+created.App.ID, nil))
	if legacyPage.Code != http.StatusOK {
		t.Fatalf("legacy share URL must render without redirect: %d", legacyPage.Code)
	}
	wrongPlatform := httptest.NewRecorder()
	srvHandler.ServeHTTP(wrongPlatform, httptest.NewRequest(http.MethodGet, "/s/ios/"+created.App.ID, nil))
	if wrongPlatform.Code != http.StatusNotFound {
		t.Fatalf("wrong platform returned %d", wrongPlatform.Code)
	}
	firstLink := downloadFromMarkup(t, string(landHTML), "apk")
	parsedFirst, err := url.Parse(firstLink)
	if err != nil || parsedFirst.Query().Get("release") != strconv.FormatInt(created.App.ActiveReleaseID, 10) {
		t.Fatalf("initial page did not bind active release: %s", firstLink)
	}

	// Download APK directly
	dlResp, err := client.Get(ts.URL + firstLink)
	if err != nil {
		t.Fatal(err)
	}
	dlBytes, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || dlResp.Header.Get("Content-Type") != "application/vnd.android.package-archive" || len(dlBytes) == 0 {
		t.Fatalf("APK download check failed: status=%d ct=%q len=%d", dlResp.StatusCode, dlResp.Header.Get("Content-Type"), len(dlBytes))
	}

	if err := store.CreateApp(&db.App{ID: "taken-slug", Platform: db.PlatformIOS}); err != nil {
		t.Fatal(err)
	}
	for slug, want := range map[string]int{"missing/slash": http.StatusBadRequest, "TAKEN-SLUG": http.StatusConflict} {
		body, err := json.Marshal(map[string]string{"name": "Should not save", "share_slug": slug})
		if err != nil {
			t.Fatal(err)
		}
		request, err := http.NewRequest(http.MethodPatch, ts.URL+"/api/admin/apps/"+created.App.ID, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("share slug %q returned %d, want %d", slug, response.StatusCode, want)
		}
	}
	rejected, err := store.GetApp(created.App.ID)
	if err != nil || rejected.ShareSlug != created.App.ShareSlug || rejected.Name != created.App.Name {
		t.Fatalf("invalid edit changed app: %+v %v", rejected, err)
	}

	// Update app info and share name
	patchReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/admin/apps/"+created.App.ID, strings.NewReader(`{"name":"安卓正式版","release_notes":"修复登录问题","share_slug":"Android-QCS"}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := client.Do(patchReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = patchResp.Body.Close()
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 update info, got %d", patchResp.StatusCode)
	}

	t.Run("publish version and keep earlier signed links", func(t *testing.T) {
		// The page renders RFC3339 timestamps to whole seconds.
		time.Sleep(time.Until(created.App.CreatedAt.Truncate(time.Second).Add(time.Second)))
		newAPK := buildVersionedDummyAPK(t, "1.5.3", 53)
		var packageBody bytes.Buffer
		writer := multipart.NewWriter(&packageBody)
		file, err := writer.CreateFormFile("package", "next.apk")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(newAPK); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		upload, err := http.NewRequest(http.MethodPost, ts.URL+"/api/admin/apps/"+created.App.ID+"/releases", &packageBody)
		if err != nil {
			t.Fatal(err)
		}
		upload.Header.Set("Content-Type", writer.FormDataContentType())
		published, err := client.Do(upload)
		if err != nil {
			t.Fatal(err)
		}
		defer published.Body.Close()
		if published.StatusCode != http.StatusOK && published.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(published.Body)
			t.Fatalf("publish returned %d: %s", published.StatusCode, raw)
		}
		app, err := store.GetApp(created.App.ID)
		if err != nil {
			t.Fatal(err)
		}
		latest, err := store.GetRelease(app.ID, app.ActiveReleaseID)
		if err != nil {
			t.Fatal(err)
		}
		if latest.ID == created.App.ActiveReleaseID || latest.Version != "1.5.3" || latest.FilePath != app.IPAPath || !latest.CreatedAt.After(created.App.CreatedAt) {
			t.Fatalf("published app and active release differ: %+v %+v", app, latest)
		}

		landing := httptest.NewRecorder()
		srvHandler.ServeHTTP(landing, httptest.NewRequest(http.MethodGet, "/s/android/Android-QCS", nil))
		page := landing.Body.String()
		uploadedTime := `id="uploadedTime" data-iso="` + latest.CreatedAt.UTC().Format(time.RFC3339) + `"`
		if landing.Code != http.StatusOK || !strings.Contains(page, uploadedTime) || !strings.Contains(page, "v1.5.2") {
			t.Fatalf("page missing latest upload time or history (HTTP %d)", landing.Code)
		}
		if hits := regexp.MustCompile(`href="[^"]*/download/[^"]+\.apk\?`).FindAllString(page, -1); len(hits) != 1 {
			t.Fatalf("public page has %d APK links, want only the active release", len(hits))
		}
		latestLink := downloadFromMarkup(t, page, "apk")
		parsedLatest, err := url.Parse(latestLink)
		if err != nil || parsedLatest.Query().Get("release") != strconv.FormatInt(latest.ID, 10) {
			t.Fatalf("page did not sign active release: %s", latestLink)
		}
		for _, tc := range []struct {
			url  string
			body []byte
		}{{firstLink, dlBytes}, {latestLink, newAPK}} {
			res := httptest.NewRecorder()
			srvHandler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, tc.url, nil))
			if res.Code != http.StatusOK || !bytes.Equal(res.Body.Bytes(), tc.body) ||
				res.Header().Get("Content-Disposition") != `attachment; filename="Android-QCS.apk"` {
				t.Fatalf("download for %s returned the wrong file, filename or status", tc.url)
			}
		}

		activate, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/admin/apps/%s/releases/%d/activate", ts.URL, app.ID, created.App.ActiveReleaseID), nil)
		if err != nil {
			t.Fatal(err)
		}
		activated, err := client.Do(activate)
		if err != nil {
			t.Fatal(err)
		}
		activated.Body.Close()
		if activated.StatusCode != http.StatusOK {
			t.Fatalf("roll back release returned %d", activated.StatusCode)
		}
		landing = httptest.NewRecorder()
		srvHandler.ServeHTTP(landing, httptest.NewRequest(http.MethodGet, "/s/android/Android-QCS", nil))
		rolledBack, err := url.Parse(downloadFromMarkup(t, landing.Body.String(), "apk"))
		if err != nil || rolledBack.Query().Get("release") != strconv.FormatInt(created.App.ActiveReleaseID, 10) {
			t.Fatalf("rollback did not restore release %d", created.App.ActiveReleaseID)
		}
	})

	// Reject replacing Android app with IPA
	var ipaBody bytes.Buffer
	imw := multipart.NewWriter(&ipaBody)
	ifw, _ := imw.CreateFormFile("package", "wrong.ipa")
	_, _ = ifw.Write(buildDummyIPA(t))
	_ = imw.Close()
	repReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/admin/apps/"+created.App.ID+"/package", &ipaBody)
	repReq.Header.Set("Content-Type", imw.FormDataContentType())
	repResp, err := client.Do(repReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = repResp.Body.Close()
	if repResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on cross-platform replace, got %d", repResp.StatusCode)
	}

	// Delete APK app
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/admin/apps/"+created.App.ID, nil)
	delResp, err := client.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delResp.StatusCode)
	}
	if _, err := os.Stat(created.App.IPAPath); !os.IsNotExist(err) {
		t.Fatalf("expected raw APK file to be deleted")
	}
}

func TestZeroConfigSQLiteSettingsAndSetup(t *testing.T) {
	t.Setenv("OTA_ADMIN_USERNAME", "")
	t.Setenv("OTA_ADMIN_PASSWORD", "")
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")

	// Start with pure defaults & SQLite only (no config file)
	cfg, err := config.New(dataDir)
	if err != nil {
		t.Fatalf("config.New failed: %v", err)
	}
	if cfg.Snapshot().Server.Listen != ":8188" {
		t.Fatalf("expected default listen :8188, got %s", cfg.Snapshot().Server.Listen)
	}

	if err := qrcode.InitFonts(regularFontTTF, boldFontTTF); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}

	sigMgr := signer.NewManager(cfg, store, apple.NewClient(cfg))
	srvHandler, err := handler.NewServer(cfg, store, sigMgr, webFS)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srvHandler)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// Before setup, the page asks for a code without revealing it.
	adminResp, err := client.Get(ts.URL + "/admin")
	if err != nil {
		t.Fatal(err)
	}
	adminHTML, _ := io.ReadAll(adminResp.Body)
	_ = adminResp.Body.Close()
	setupCode := srvHandler.AdminSetupCode()
	if setupCode == "" || strings.Contains(string(adminHTML), setupCode) ||
		!strings.Contains(string(adminHTML), `data-setup="true"`) ||
		!strings.Contains(string(adminHTML), `id="setupCode"`) {
		t.Fatal("expected setup form without the setup code")
	}

	postAuth := func(path, body string, want int) {
		t.Helper()
		resp, err := client.Post(ts.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s returned %d, want %d", path, resp.StatusCode, want)
		}
	}
	postAuth("/api/admin/login", `{"username":"liyaqi","password":"123456"}`, http.StatusBadRequest)
	postAuth("/api/admin/setup", `{"username":"launch-admin","password":"initial123"}`, http.StatusForbidden)
	postAuth("/api/admin/setup", fmt.Sprintf(`{"setup_code":%q,"username":"","password":"initial123"}`, setupCode), http.StatusBadRequest)
	setupBody := fmt.Sprintf(`{"setup_code":%q,"username":"launch-admin","password":"initial123"}`, setupCode)
	postAuth("/api/admin/setup", setupBody, http.StatusCreated)
	if srvHandler.AdminSetupCode() != "" {
		t.Fatal("setup code remained active")
	}
	postAuth("/api/admin/setup", setupBody, http.StatusConflict)
	postAuth("/api/admin/login", `{"username":"other","password":"initial123"}`, http.StatusUnauthorized)
	postAuth("/api/admin/login", `{"username":"liyaqi","password":"123456"}`, http.StatusUnauthorized)

	loginPage, err := client.Get(ts.URL + "/admin")
	if err != nil {
		t.Fatal(err)
	}
	loginHTML, err := io.ReadAll(loginPage.Body)
	_ = loginPage.Body.Close()
	if err != nil || !strings.Contains(string(loginHTML), `data-setup="false"`) ||
		strings.Contains(string(loginHTML), `id="setupCode"`) {
		t.Fatalf("expected login form after setup: %v", err)
	}

	// 3. Upload a .p8 cert file via settings API
	var certBody bytes.Buffer
	cmw := multipart.NewWriter(&certBody)
	_ = cmw.WriteField("kind", "p8")
	cfw, _ := cmw.CreateFormFile("file", "AuthKey_TEST.p8")
	_, _ = cfw.Write([]byte("-----BEGIN PRIVATE KEY-----\ntest\n-----END PRIVATE KEY-----\n"))
	_ = cmw.Close()
	certReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/admin/settings/upload-cert", &certBody)
	certReq.Header.Set("Content-Type", cmw.FormDataContentType())
	certResp, err := client.Do(certReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = certResp.Body.Close()
	if certResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 cert upload, got %d", certResp.StatusCode)
	}

	// 4. Update domain, admin credentials, apple key/issuer, and mobileconfig org via PUT /api/admin/settings
	putReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/admin/settings", strings.NewReader(`{
		"domain": "ota.myteam.com",
		"admin_username": "next-admin",
		"new_password": "newpass888",
		"apple_key_id": "KEY1234567",
		"apple_issuer_id": "issuer-uuid-1234",
		"apple_bundle_id_pattern": "com.myteam.*",
		"mobileconfig_organization": "MyTeam Inc"
	}`))
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := client.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 save settings, got %d", putResp.StatusCode)
	}

	ts.Close()
	_ = store.Close()

	// 5. Simulate restart: reload defaults + reopen SQLite -> all settings & updated credentials restored!
	cfg2, err := config.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store2, err := db.Open(cfg2.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()

	if err := cfg2.SyncWithStore(store2); err != nil {
		t.Fatal(err)
	}
	snap := cfg2.Snapshot()
	if snap.Server.Domain != "https://ota.myteam.com" {
		t.Fatalf("expected persisted domain https://ota.myteam.com, got %q", snap.Server.Domain)
	}
	if snap.Apple.KeyID != "KEY1234567" || snap.Apple.IssuerID != "issuer-uuid-1234" || snap.Apple.P8Path == "" {
		t.Fatalf("expected persisted apple settings, got %+v", snap.Apple)
	}
	if snap.Mobileconfig.Organization != "MyTeam Inc" {
		t.Fatalf("expected persisted mobileconfig org MyTeam Inc, got %q", snap.Mobileconfig.Organization)
	}
	if cfg2.CheckAdminCredentials("launch-admin", "initial123") {
		t.Fatal("expected old credentials to fail after update")
	}
	if !cfg2.CheckAdminCredentials("next-admin", "newpass888") {
		t.Fatal("expected updated credentials to verify")
	}
}

func TestLegacyAdminCredentialsOnUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name, username, password string
		custom                   bool
	}{
		{name: "factory", username: "liyaqi", password: "123456"},
		{name: "custom", username: "existing-admin", password: "custom123", custom: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			store, err := db.Open(cfg.DBPath())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			hash, err := config.HashPassword(tc.password)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetSettings(map[string]string{
				"initialized": "1", "admin_username": tc.username, "admin_password_hash": hash,
				"session_secret": "old-session-secret", "domain": "https://ota.example.com",
			}); err != nil {
				t.Fatal(err)
			}
			srv, err := handler.NewServer(cfg, store, signer.NewManager(cfg, store, apple.NewClient(cfg)), webFS)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.CheckAdminCredentials(tc.username, tc.password) != tc.custom ||
				(cfg.SessionSecret() == "old-session-secret") != tc.custom ||
				(srv.AdminSetupCode() == "") != tc.custom {
				t.Fatal("unexpected admin credentials, sessions, or setup state after upgrade")
			}
			if cfg.Snapshot().Server.Domain != "https://ota.example.com" {
				t.Fatal("upgrade modified unrelated settings")
			}
			if !tc.custom {
				settings, err := store.GetAllSettings()
				if err != nil || settings["admin_username"] != "" || settings["admin_password_hash"] != "" {
					t.Fatalf("factory credentials remained in store after migration: %v", err)
				}
			}
		})
	}
}

func TestPerAppDirsReleasesSigningAndSQLiteBackups(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	cfg, err := config.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) {
		c.Server.AdminUsername = "test-admin"
		c.Server.AdminPassword = "secret123"
	})
	if err := qrcode.InitFonts(regularFontTTF, boldFontTTF); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	sigMgr := signer.NewManager(cfg, store, apple.NewClient(cfg))
	srvHandler, err := handler.NewServer(cfg, store, sigMgr, webFS)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srvHandler)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	loginResp, err := client.Post(ts.URL+"/api/admin/login", "application/json", strings.NewReader(`{"username":"test-admin","password":"secret123"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()

	uploadAPK := func(nameOverride, notes string) db.App {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("package", "app_release.apk")
		_, _ = fw.Write(buildDummyAPK(t))
		if nameOverride != "" {
			_ = mw.WriteField("name", nameOverride)
		}
		if notes != "" {
			_ = mw.WriteField("release_notes", notes)
		}
		_ = mw.Close()

		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/admin/apps", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("upload failed %d: %s", resp.StatusCode, string(raw))
		}
		var out struct {
			App db.App `json:"app"`
		}
		_ = decodeAPIData(resp.Body, &out)
		return out.App
	}

	// 1. Two distinct apps both uploaded as "app_release.apk" -> stored in raw_apk/{id}/{release_id}/v1.5.2_b52.apk without conflict
	app1 := uploadAPK("AppOne", "v1 notes")
	app2 := uploadAPK("AppTwo", "v1 notes")
	if app1.ID == app2.ID || app1.IPAPath == app2.IPAPath {
		t.Fatalf("expected isolated app paths, got %s and %s", app1.IPAPath, app2.IPAPath)
	}
	app1Rel1Str := strconv.FormatInt(app1.ActiveReleaseID, 10)
	app2Rel1Str := strconv.FormatInt(app2.ActiveReleaseID, 10)
	if !strings.Contains(app1.IPAPath, filepath.Join("raw_apk", app1.ID, app1Rel1Str, "v1.5.2_b52.apk")) {
		t.Fatalf("unexpected app1 path: %s", app1.IPAPath)
	}
	if !strings.Contains(app2.IPAPath, filepath.Join("raw_apk", app2.ID, app2Rel1Str, "v1.5.2_b52.apk")) {
		t.Fatalf("unexpected app2 path: %s", app2.IPAPath)
	}
	if app1.SHA256 == "" || app1.FileName != "v1.5.2_b52.apk" {
		t.Fatalf("expected sha256 and versioned file_name populated, got %+v", app1)
	}

	// 2. Replace app1 with another release -> preserves previous release in app_releases & stores per-release package + icon
	var repBody bytes.Buffer
	rmw := multipart.NewWriter(&repBody)
	rfw, _ := rmw.CreateFormFile("package", "app_release.apk")
	_, _ = rfw.Write(buildDummyAPK(t))
	_ = rmw.WriteField("release_notes", "v2 release")
	_ = rmw.Close()
	repReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/admin/apps/"+app1.ID+"/package", &repBody)
	repReq.Header.Set("Content-Type", rmw.FormDataContentType())
	repResp, err := client.Do(repReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = repResp.Body.Close()
	if repResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 replace, got %d", repResp.StatusCode)
	}

	relsResp, err := client.Get(ts.URL + "/api/admin/apps/" + app1.ID + "/releases")
	if err != nil {
		t.Fatal(err)
	}
	var relData struct {
		Releases []db.AppRelease `json:"releases"`
	}
	_ = decodeAPIData(relsResp.Body, &relData)
	_ = relsResp.Body.Close()
	if len(relData.Releases) != 2 {
		t.Fatalf("expected 2 releases for app1, got %d", len(relData.Releases))
	}
	if relData.Releases[0].FilePath == relData.Releases[1].FilePath {
		t.Fatalf("expected distinct release file paths, both are %s", relData.Releases[0].FilePath)
	}

	// Edit active release version & build -> renames file on disk to v2.0.0_b200.apk and syncs apps table
	activeRelID := relData.Releases[0].ID
	oldActivePath := relData.Releases[0].FilePath
	editRelReq, _ := http.NewRequest(
		http.MethodPatch,
		ts.URL+"/api/admin/apps/"+app1.ID+"/releases/"+strconv.FormatInt(activeRelID, 10),
		strings.NewReader(`{"version":"2.0.0","build":"200","release_notes":"edited v2"}`),
	)
	editRelReq.Header.Set("Content-Type", "application/json")
	editRelResp, err := client.Do(editRelReq)
	if err != nil {
		t.Fatal(err)
	}
	var editRelOut struct {
		App     db.App        `json:"app"`
		Release db.AppRelease `json:"release"`
	}
	_ = decodeAPIData(editRelResp.Body, &editRelOut)
	_ = editRelResp.Body.Close()
	if editRelResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 edit release, got %d", editRelResp.StatusCode)
	}
	if editRelOut.App.Version != "2.0.0" || editRelOut.App.Build != "200" || editRelOut.Release.FileName != "v2.0.0_b200.apk" {
		t.Fatalf("expected renamed release and synced app, got app=%+v rel=%+v", editRelOut.App, editRelOut.Release)
	}
	if _, err := os.Stat(editRelOut.Release.FilePath); err != nil {
		t.Fatalf("expected renamed file %s to exist: %v", editRelOut.Release.FilePath, err)
	}
	if _, err := os.Stat(oldActivePath); !os.IsNotExist(err) {
		t.Fatalf("expected old file %s to be moved", oldActivePath)
	}

	// Upload distinct icon specifically for oldRelID and verify icon route serves it separately
	oldRelID := relData.Releases[1].ID
	var iconBody bytes.Buffer
	imw := multipart.NewWriter(&iconBody)
	ifw, _ := imw.CreateFormFile("icon", "rel_icon.png")
	_, _ = ifw.Write(buildDummyPNG(t))
	_ = imw.Close()
	iconReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/admin/apps/"+app1.ID+"/releases/"+strconv.FormatInt(oldRelID, 10)+"/icon", &iconBody)
	iconReq.Header.Set("Content-Type", imw.FormDataContentType())
	iconResp, err := client.Do(iconReq)
	if err != nil {
		t.Fatal(err)
	}
	var iconOut struct {
		IconPath string `json:"icon_path"`
	}
	_ = decodeAPIData(iconResp.Body, &iconOut)
	_ = iconResp.Body.Close()
	if iconResp.StatusCode != http.StatusOK || !strings.Contains(iconOut.IconPath, filepath.Join("icons", app1.ID, strconv.FormatInt(oldRelID, 10), "icon.png")) {
		t.Fatalf("expected release-scoped icon under icons/{app_id}/{rel_id}/icon.png, got status=%d path=%s", iconResp.StatusCode, iconOut.IconPath)
	}
	relIconGetResp, err := client.Get(ts.URL + "/icons/" + app1.ID + "/" + strconv.FormatInt(oldRelID, 10) + ".png")
	if err != nil {
		t.Fatal(err)
	}
	_ = relIconGetResp.Body.Close()
	if relIconGetResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 serving release icon, got %d", relIconGetResp.StatusCode)
	}

	// Per-release signing config stored under certs/{app_id}/{rel_id}/
	var relSigBody bytes.Buffer
	rsmw := multipart.NewWriter(&relSigBody)
	_ = rsmw.WriteField("custom_bundle_id_pattern", "com.rel.custom.*")
	_ = rsmw.WriteField("custom_p12_password", "relsecret")
	rpfw, _ := rsmw.CreateFormFile("p12", "rel.p12")
	_, _ = rpfw.Write([]byte("rel-dummy-p12"))
	rmfw, _ := rsmw.CreateFormFile("mobileprovision", "rel.mobileprovision")
	_, _ = rmfw.Write([]byte("rel-dummy-prov"))
	_ = rsmw.Close()
	relSigReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/admin/apps/"+app1.ID+"/releases/"+strconv.FormatInt(oldRelID, 10)+"/signing", &relSigBody)
	relSigReq.Header.Set("Content-Type", rsmw.FormDataContentType())
	relSigResp, err := client.Do(relSigReq)
	if err != nil {
		t.Fatal(err)
	}
	var relSigOut struct {
		Release db.AppRelease `json:"release"`
	}
	_ = decodeAPIData(relSigResp.Body, &relSigOut)
	_ = relSigResp.Body.Close()
	if relSigResp.StatusCode != http.StatusOK || !strings.Contains(relSigOut.Release.CustomP12Path, filepath.Join("certs", app1.ID, strconv.FormatInt(oldRelID, 10))) {
		t.Fatalf("unexpected release signing response: status=%d rel=%+v", relSigResp.StatusCode, relSigOut.Release)
	}

	// Simulate per-release profile + signed cache files, then delete activeRelID (after activating oldRelID) and verify ALL release dirs are removed
	actResp, err := client.Post(ts.URL+"/api/admin/apps/"+app1.ID+"/releases/"+strconv.FormatInt(oldRelID, 10)+"/activate", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var actOut struct {
		App db.App `json:"app"`
	}
	_ = decodeAPIData(actResp.Body, &actOut)
	_ = actResp.Body.Close()
	if actResp.StatusCode != http.StatusOK || actOut.App.ActiveReleaseID != oldRelID || actOut.App.Version != "1.5.2" {
		t.Fatalf("expected activated old release v1.5.2, got %+v", actOut.App)
	}

	_ = os.MkdirAll(cfg.ReleaseSignedIPADir(app1.ID, activeRelID), 0o755)
	_ = os.WriteFile(filepath.Join(cfg.ReleaseSignedIPADir(app1.ID, activeRelID), "udid-x.ipa"), []byte("signed"), 0o644)
	_ = os.MkdirAll(cfg.ReleaseProfilesDir(app1.ID, activeRelID), 0o755)
	_ = os.WriteFile(filepath.Join(cfg.ReleaseProfilesDir(app1.ID, activeRelID), "prof.mobileprovision"), []byte("prov"), 0o644)
	_ = os.MkdirAll(cfg.ReleaseCertsDir(app1.ID, activeRelID), 0o755)
	_ = os.WriteFile(filepath.Join(cfg.ReleaseCertsDir(app1.ID, activeRelID), "cert.p12"), []byte("p12"), 0o644)
	_ = os.MkdirAll(cfg.ReleaseIconsDir(app1.ID, activeRelID), 0o755)
	_ = os.WriteFile(filepath.Join(cfg.ReleaseIconsDir(app1.ID, activeRelID), "icon.png"), []byte("png"), 0o644)

	delRelReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/admin/apps/"+app1.ID+"/releases/"+strconv.FormatInt(activeRelID, 10), nil)
	delRelResp, err := client.Do(delRelReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delRelResp.Body.Close()
	if delRelResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 deleting inactive release, got %d", delRelResp.StatusCode)
	}
	for _, removedDir := range []string{
		cfg.ReleaseRawAPKDir(app1.ID, activeRelID),
		cfg.ReleaseRawIPADir(app1.ID, activeRelID),
		cfg.ReleaseIconsDir(app1.ID, activeRelID),
		cfg.ReleaseCertsDir(app1.ID, activeRelID),
		cfg.ReleaseProfilesDir(app1.ID, activeRelID),
		cfg.ReleaseSignedIPADir(app1.ID, activeRelID),
	} {
		if _, err := os.Stat(removedDir); !os.IsNotExist(err) {
			t.Fatalf("expected release dir %s to be deleted", removedDir)
		}
	}

	// Download active/remaining release
	dlOldResp, err := client.Get(ts.URL + "/api/admin/apps/" + app1.ID + "/releases/" + strconv.FormatInt(oldRelID, 10) + "/download")
	if err != nil {
		t.Fatal(err)
	}
	_ = dlOldResp.Body.Close()
	if dlOldResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 downloading release, got %d", dlOldResp.StatusCode)
	}

	// 3. Per-app iOS signing certificate upload stored under certs/{id}/app/
	var sigBody bytes.Buffer
	smw := multipart.NewWriter(&sigBody)
	_ = smw.WriteField("custom_bundle_id_pattern", "com.custom.*")
	_ = smw.WriteField("custom_p12_password", "p12secret")
	pfw, _ := smw.CreateFormFile("p12", "custom.p12")
	_, _ = pfw.Write([]byte("dummy-p12"))
	mfw, _ := smw.CreateFormFile("mobileprovision", "custom.mobileprovision")
	_, _ = mfw.Write([]byte("dummy-prov"))
	_ = smw.Close()
	sigReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/admin/apps/"+app1.ID+"/signing", &sigBody)
	sigReq.Header.Set("Content-Type", smw.FormDataContentType())
	sigResp, err := client.Do(sigReq)
	if err != nil {
		t.Fatal(err)
	}
	var sigOut struct {
		App db.App `json:"app"`
	}
	_ = decodeAPIData(sigResp.Body, &sigOut)
	_ = sigResp.Body.Close()
	if sigResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 app signing update, got %d", sigResp.StatusCode)
	}
	if !strings.Contains(sigOut.App.CustomP12Path, filepath.Join("certs", app1.ID, "app")) || sigOut.App.CustomBundleIDPattern != "com.custom.*" {
		t.Fatalf("unexpected per-app signing info: %+v", sigOut.App)
	}

	// 4. Multi-version Global Certificate Profiles (certs/global/v{cert_id}/)
	createCertVersion := func(name, keyID, activate string) db.CertProfile {
		var cBody bytes.Buffer
		cmw := multipart.NewWriter(&cBody)
		_ = cmw.WriteField("name", name)
		_ = cmw.WriteField("key_id", keyID)
		_ = cmw.WriteField("issuer_id", "issuer-test")
		_ = cmw.WriteField("bundle_id_pattern", "com.cert.*")
		_ = cmw.WriteField("p12_password", "pass123")
		if activate != "" {
			_ = cmw.WriteField("activate", activate)
		}
		cfw, _ := cmw.CreateFormFile("p12", "cert.p12")
		_, _ = cfw.Write([]byte("cert-p12-bytes"))
		_ = cmw.Close()

		cReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/admin/certs", &cBody)
		cReq.Header.Set("Content-Type", cmw.FormDataContentType())
		cResp, err := client.Do(cReq)
		if err != nil {
			t.Fatal(err)
		}
		defer cResp.Body.Close()
		if cResp.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(cResp.Body)
			t.Fatalf("create cert version failed %d: %s", cResp.StatusCode, string(raw))
		}
		var out struct {
			Cert db.CertProfile `json:"cert"`
		}
		_ = decodeAPIData(cResp.Body, &out)
		return out.Cert
	}

	certV1 := createCertVersion("Cert v1", "KEYV1", "1")
	certV2 := createCertVersion("Cert v2", "KEYV2", "1")
	if !strings.Contains(certV2.P12Path, filepath.Join("certs", "global", fmt.Sprintf("v%d", certV2.ID))) {
		t.Fatalf("expected certs/global/v{id}/ path, got %s", certV2.P12Path)
	}
	if cfg.Snapshot().Apple.KeyID != "KEYV2" {
		t.Fatalf("expected global config synced to KEYV2, got %q", cfg.Snapshot().Apple.KeyID)
	}

	// Delete inactive certV1 -> cleans certs/global/v1 directory too
	delCertReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/admin/certs/"+strconv.FormatInt(certV1.ID, 10), nil)
	delCertResp, err := client.Do(delCertReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delCertResp.Body.Close()
	if delCertResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 deleting inactive cert version, got %d", delCertResp.StatusCode)
	}
	if _, err := os.Stat(cfg.GlobalCertVersionDir(certV1.ID)); !os.IsNotExist(err) {
		t.Fatalf("expected cert version dir %s to be deleted", cfg.GlobalCertVersionDir(certV1.ID))
	}

	// 5. Rolling SQLite backups (current + bak.1 + bak.2)
	for range 2 {
		bResp, err := client.Post(ts.URL+"/api/admin/backups", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = bResp.Body.Close()
		if bResp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 backup creation, got %d", bResp.StatusCode)
		}
	}

	listBakResp, err := client.Get(ts.URL + "/api/admin/backups")
	if err != nil {
		t.Fatal(err)
	}
	var bakList struct {
		Backups []db.BackupInfo `json:"backups"`
	}
	_ = decodeAPIData(listBakResp.Body, &bakList)
	_ = listBakResp.Body.Close()
	if len(bakList.Backups) != 3 || !bakList.Backups[0].Exists || !bakList.Backups[1].Exists || !bakList.Backups[2].Exists {
		t.Fatalf("expected current + bak.1 + bak.2 to exist, got %+v", bakList.Backups)
	}

	dlBakResp, err := client.Get(ts.URL + "/api/admin/backups/2/download")
	if err != nil {
		t.Fatal(err)
	}
	bakBytes, _ := io.ReadAll(dlBakResp.Body)
	_ = dlBakResp.Body.Close()
	if dlBakResp.StatusCode != http.StatusOK || !strings.HasPrefix(string(bakBytes), "SQLite format 3") {
		t.Fatalf("expected valid SQLite backup download, status=%d", dlBakResp.StatusCode)
	}
}

func TestProjectDistributionLinks(t *testing.T) {
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) {
		c.Server.AdminUsername = "test-admin"
		c.Server.AdminPassword = "secret123"
		c.Server.SessionSecret = "fixedtestsecret"
	})
	store, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	apk := filepath.Join(t.TempDir(), "test.apk")
	if err := os.WriteFile(apk, []byte("project APK"), 0600); err != nil {
		t.Fatal(err)
	}
	android := &db.App{ID: "apkone", ShareSlug: "existing-android", Platform: db.PlatformAndroid, Name: "QCS Android", Version: "1", Status: 1, IPAPath: apk}
	ios := &db.App{ID: "ipaone", ShareSlug: "existing-ios", Platform: db.PlatformIOS, Name: "QCS iOS", Version: "2", Status: 1}
	standalone := &db.App{ID: "apktwo", ShareSlug: "independent", Platform: db.PlatformAndroid, Name: "Other APK", Status: 1}
	for _, app := range []*db.App{android, ios, standalone} {
		if err := store.CreateApp(app); err != nil {
			t.Fatal(err)
		}
	}
	older := &db.AppRelease{AppID: android.ID, Version: "0.9", FilePath: apk}
	active := &db.AppRelease{AppID: android.ID, Version: "1", FilePath: apk, FileSize: int64(len("project APK"))}
	iosRelease := &db.AppRelease{AppID: ios.ID, Version: "2"}
	for _, release := range []*db.AppRelease{older, active, iosRelease} {
		if err := store.CreateRelease(release); err != nil {
			t.Fatal(err)
		}
	}
	for _, release := range []*db.AppRelease{active, iosRelease} {
		if _, err := store.ActivateRelease(release.AppID, release.ID); err != nil {
			t.Fatal(err)
		}
	}
	srv, err := handler.NewServer(cfg, store, signer.NewManager(cfg, store, apple.NewClient(cfg)), webFS)
	if err != nil {
		t.Fatal(err)
	}

	var cookies []*http.Cookie
	request := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		srv.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %.220s", method, path, response.Code, want, response.Body.String())
		}
		return response
	}

	const projects = "/api/admin/projects"
	projectJSON := `{"name":"质量管理","share_slug":"qcs-suite"}`
	request(http.MethodPost, projects, projectJSON, http.StatusUnauthorized)
	login := request(http.MethodPost, "/api/admin/login", `{"username":"test-admin","password":"secret123"}`, http.StatusOK)
	cookies = login.Result().Cookies()

	legacyAPK := downloadFromMarkup(t, request(http.MethodGet, "/s/existing-android", "", http.StatusOK).Body.String(), "apk")
	request(http.MethodPost, projects, `{"name":"冲突项目","share_slug":"EXISTING-ANDROID"}`, http.StatusConflict)
	request(http.MethodPost, projects, `{"name":"错误项目","share_slug":"with/slash"}`, http.StatusBadRequest)

	create := request(http.MethodPost, projects, projectJSON, http.StatusCreated)
	var created struct {
		Project db.Project `json:"project"`
	}
	if err := decodeAPIData(bytes.NewReader(create.Body.Bytes()), &created); err != nil || created.Project.ID <= 0 {
		t.Fatalf("created project not returned: %s (%v)", create.Body, err)
	}
	base := fmt.Sprintf("%s/%d", projects, created.Project.ID)
	request(http.MethodPost, projects, `{"name":"另一项目","share_slug":"QCS-SUITE"}`, http.StatusConflict)
	request(http.MethodPatch, "/api/admin/apps/apktwo", `{"name":"Other APK","share_slug":"QCS-SUITE"}`, http.StatusConflict)
	request(http.MethodGet, "/s/ios/qcs-suite", "", http.StatusNotFound)
	request(http.MethodPut, base+"/apps/ios", `{"app_id":"apkone"}`, http.StatusConflict)
	request(http.MethodPut, base+"/apps/android", `{"app_id":"apkone"}`, http.StatusNoContent)
	request(http.MethodPut, base+"/apps/ios", `{"app_id":"ipaone"}`, http.StatusNoContent)
	request(http.MethodPut, base+"/apps/android", `{"app_id":"apktwo"}`, http.StatusConflict)

	appEndpoint := "/api/admin/apps/" + android.ID
	request(http.MethodPatch, appEndpoint, `{"name":"changed","share_slug":"changed","release_notes":"rejected"}`, http.StatusConflict)
	request(http.MethodPatch, appEndpoint, `{"name":"changed"}`, http.StatusConflict)
	request(http.MethodPatch, appEndpoint, `{"share_slug":"changed"}`, http.StatusConflict)
	linked, err := store.GetApp(android.ID)
	if err != nil {
		t.Fatal(err)
	}
	if linked.Name != android.Name || linked.ShareSlug != android.ShareSlug || linked.ReleaseNotes != "" {
		t.Fatalf("rejected patch modified linked app: %+v", linked)
	}
	linked.Name = "metadata from replacement upload"
	if err := store.UpdateAppPackage(linked); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPatch, appEndpoint, `{"release_notes":"Project release notes"}`, http.StatusOK)
	adminReleases := request(http.MethodGet, appEndpoint+"/releases", "", http.StatusOK)
	if adminReleases.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("admin release list must not be cached")
	}
	updatedRelease, err := store.GetRelease(android.ID, active.ID)
	if err != nil || updatedRelease.ReleaseNotes != "Project release notes" {
		t.Fatalf("active release did not receive edited notes: %+v (%v)", updatedRelease, err)
	}
	request(http.MethodPatch, appEndpoint+"/status", `{"status":0}`, http.StatusOK)
	unavailable := request(http.MethodGet, "/s/android/qcs-suite", "", http.StatusGone)
	if unavailable.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unpublished landing response could be stale after re-enabling")
	}
	request(http.MethodPatch, appEndpoint+"/status", `{"status":1}`, http.StatusOK)

	for _, path := range []string{"/s/android/qcs-suite", "/s/android/existing-android", "/s/existing-android"} {
		body := request(http.MethodGet, path, "", http.StatusOK).Body.String()
		if !strings.Contains(body, "QCS Android") || !strings.Contains(body, `href="/s/ios/qcs-suite"`) {
			t.Fatalf("Android project page at %s has the wrong app or platform switch", path)
		}
	}
	if body := request(http.MethodGet, "/s/ios/qcs-suite", "", http.StatusOK).Body.String(); !strings.Contains(body, "QCS iOS") ||
		!strings.Contains(body, `href="/s/android/qcs-suite"`) {
		t.Fatal("iOS project page has the wrong app or platform switch")
	}
	request(http.MethodGet, "/api/projects/existing-android/android/releases", "", http.StatusNotFound)

	request(http.MethodGet, "/api/apps/qcs-suite/releases?platform=android", "", http.StatusOK)
	request(http.MethodGet, "/api/apps/qcs-suite/releases?platform=ios", "", http.StatusOK)
	request(http.MethodGet, "/api/apps/existing-android/releases?platform=android", "", http.StatusNotFound)
	request(http.MethodGet, "/api/apps/independent/releases?platform=ios", "", http.StatusNotFound)
	request(http.MethodGet, "/api/apps/independent/releases", "", http.StatusBadRequest)
	standaloneRelease := &db.AppRelease{AppID: standalone.ID, Version: "3", FilePath: apk, FileSize: int64(len("project APK"))}
	if err := store.CreateRelease(standaloneRelease); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateRelease(standalone.ID, standaloneRelease.ID); err != nil {
		t.Fatal(err)
	}
	standaloneCatalog := request(http.MethodGet, "/api/apps/independent/releases?platform=android", "", http.StatusOK)
	var standaloneResult struct {
		Identifier string `json:"identifier"`
		Latest     struct {
			DownloadURL string `json:"download_url"`
		} `json:"latest"`
		Versions []json.RawMessage `json:"versions"`
	}
	if err := decodeAPIData(bytes.NewReader(standaloneCatalog.Body.Bytes()), &standaloneResult); err != nil || standaloneResult.Identifier != "independent" || len(standaloneResult.Versions) != 1 {
		t.Fatalf("invalid standalone catalog: %s (%v)", standaloneCatalog.Body, err)
	}
	standaloneURL, err := url.Parse(standaloneResult.Latest.DownloadURL)
	if err != nil || standaloneURL.Path != "/download/apktwo.apk" {
		t.Fatalf("invalid standalone signed URL: %s (%v)", standaloneResult.Latest.DownloadURL, err)
	}
	if download := request(http.MethodGet, standaloneURL.RequestURI(), "", http.StatusOK); download.Body.String() != "project APK" {
		t.Fatal("standalone download has incorrect content")
	}
	request(http.MethodGet, "/internal/esa/verify-apk"+standaloneURL.RequestURI(), "", http.StatusOK)
	catalog := request(http.MethodGet, "/api/projects/qcs-suite/android/releases", "", http.StatusOK)
	if catalog.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("release catalog with signed URLs must not be cached")
	}
	type catalogEntry struct {
		ReleaseID   int64  `json:"release_id"`
		Version     string `json:"version"`
		FileName    string `json:"file_name"`
		FileSize    int64  `json:"file_size"`
		DownloadURL string `json:"download_url"`
		InstallURL  string `json:"install_url"`
	}
	type catalogResponse struct {
		ProjectID string         `json:"project_id"`
		Platform  string         `json:"platform"`
		Latest    catalogEntry   `json:"latest"`
		Versions  []catalogEntry `json:"versions"`
	}
	var published catalogResponse
	if err := decodeAPIData(bytes.NewReader(catalog.Body.Bytes()), &published); err != nil {
		t.Fatal(err)
	}
	const namedAPK = "/download/qcs-suite_android_1.apk"
	if published.ProjectID != "qcs-suite" || published.Platform != "android" ||
		published.Latest.ReleaseID != active.ID || published.Latest.FileName != "qcs-suite_android_1.apk" ||
		published.Latest.FileSize != active.FileSize || len(published.Versions) != 2 ||
		published.Versions[1].ReleaseID != older.ID || published.Versions[1].DownloadURL != "" {
		t.Fatalf("unexpected Android catalog: %+v", published)
	}
	download, err := url.Parse(published.Latest.DownloadURL)
	if err != nil || download.Path != namedAPK || download.Query().Get("release") != strconv.FormatInt(active.ID, 10) {
		t.Fatalf("catalog did not sign the named APK for the active release: %v, %v", download, err)
	}
	canonicalShare := request(http.MethodGet, "/s/android/qcs-suite", "", http.StatusOK).Body.String()
	if !strings.HasPrefix(downloadFromMarkup(t, canonicalShare, "apk"), namedAPK+"?") {
		t.Fatal("canonical project share page did not use the named APK URL")
	}
	if !strings.HasPrefix(legacyAPK, "/download/apkone.apk?") {
		t.Fatal("legacy share page stopped using the compatible URL format")
	}
	namedLink := download.RequestURI()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		verify := request(method, "/internal/esa/verify-apk"+namedLink, "", http.StatusOK)
		if verify.Body.Len() != 0 || verify.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal("ESA verification must remain bodyless and uncacheable")
		}
		request(method, "/internal/esa/verify-apk"+strings.Replace(namedLink, "qcs-suite", "other-project", 1), "", http.StatusForbidden)
	}
	namedDownload := request(http.MethodGet, namedLink, "", http.StatusOK)
	if namedDownload.Header().Get("Content-Disposition") != `attachment; filename="qcs-suite_android_1.apk"` {
		t.Fatal("named download did not preserve its signed filename")
	}

	var iosCatalog catalogResponse
	response := request(http.MethodGet, "/api/projects/qcs-suite/ios/releases", "", http.StatusOK)
	if err := decodeAPIData(bytes.NewReader(response.Body.Bytes()), &iosCatalog); err != nil ||
		iosCatalog.Latest.ReleaseID != iosRelease.ID || iosCatalog.Latest.DownloadURL != "" ||
		!strings.HasSuffix(iosCatalog.Latest.InstallURL, "/s/ios/qcs-suite") ||
		iosCatalog.Latest.FileName != "qcs-suite_ios_2.ipa" {
		t.Fatalf("iOS must use its device-specific install flow: %+v (%v)", iosCatalog, err)
	}

	res := request(http.MethodGet, legacyAPK, "", http.StatusOK)
	if res.Body.String() != "project APK" || res.Header().Get("Content-Disposition") != `attachment; filename="qcs-suite_android_1.apk"` {
		t.Fatal("original signed APK failed or filename did not follow project slug")
	}
	var list struct {
		Apps     []db.App     `json:"apps"`
		Projects []db.Project `json:"projects"`
	}
	resp := request(http.MethodGet, "/api/admin/apps", "", http.StatusOK)
	if resp.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("admin project and app list must not be cached")
	}
	if err := decodeAPIData(bytes.NewReader(resp.Body.Bytes()), &list); err != nil || len(list.Projects) != 1 || len(list.Apps) != 3 {
		t.Fatalf("admin list does not include project and apps: %v", err)
	}

	request(http.MethodPatch, base, `{"name":"改名后的项目","share_slug":"qcs-mobile"}`, http.StatusOK)
	renamedDownload := request(http.MethodGet, namedLink, "", http.StatusOK)
	if renamedDownload.Header().Get("Content-Disposition") != `attachment; filename="qcs-suite_android_1.apk"` {
		t.Fatal("project rename changed an already-issued signed filename")
	}
	if res := request(http.MethodGet, "/s/android/qcs-mobile", "", http.StatusOK); !strings.Contains(res.Body.String(), "/download/qcs-mobile_android_1.apk?") {
		t.Fatal("project rename did not affect newly issued URLs")
	}
	request(http.MethodGet, "/s/ios/qcs-mobile", "", http.StatusOK)
	request(http.MethodGet, "/s/android/qcs-suite", "", http.StatusNotFound)
	request(http.MethodPut, base+"/apps/ios", `{}`, http.StatusBadRequest)
	request(http.MethodPut, base+"/apps/ios", `{"app_id":""}`, http.StatusNoContent)
	request(http.MethodGet, "/s/ios/qcs-mobile", "", http.StatusNotFound)
	request(http.MethodGet, "/s/ios/existing-ios", "", http.StatusOK)
}
