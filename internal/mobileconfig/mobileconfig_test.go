package mobileconfig

import (
	"strings"
	"testing"
)

func TestBuildUDIDProfileAndManifest(t *testing.T) {
	prof, err := BuildUDIDProfile("星辰App", "Example Org", "https://ota.example.com/callback?app=a8x9k2", "", "", "")
	if err != nil {
		t.Fatalf("BuildUDIDProfile: %v", err)
	}
	s := string(prof)
	if !strings.Contains(s, "https://ota.example.com/callback?app=a8x9k2") {
		t.Fatal("missing callback URL in mobileconfig")
	}
	if !strings.Contains(s, "<string>UDID</string>") {
		t.Fatal("missing UDID attribute")
	}

	manifest := string(BuildOTAManifest(
		"https://ota.example.com/download/a8x9k2_00008110.ipa",
		"https://ota.example.com/icons/a8x9k2.png",
		"com.example.demo",
		"1.2.0",
		"星辰App & Test",
	))
	if !strings.Contains(manifest, "星辰App &amp; Test") {
		t.Fatal("manifest XML escaping failed")
	}
	if !strings.Contains(manifest, "software-package") {
		t.Fatal("manifest missing software-package")
	}
}

func TestParseCallbackPayload(t *testing.T) {
	signedBody := append([]byte{0x30, 0x82, 0x01, 0x00}, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>PRODUCT</key>
	<string>iPhone16,2</string>
	<key>UDID</key>
	<string>00008130-0011223344556677</string>
	<key>VERSION</key>
	<string>18.1</string>
</dict>
</plist>`)...)
	signedBody = append(signedBody, []byte{0x01, 0x02, 0x03}...)

	cb, err := ParseCallbackPayload(signedBody)
	if err != nil {
		t.Fatalf("ParseCallbackPayload: %v", err)
	}
	if cb.UDID != "00008130-0011223344556677" || cb.Product != "iPhone16,2" || cb.Version != "18.1" {
		t.Fatalf("unexpected callback struct: %+v", cb)
	}
}
