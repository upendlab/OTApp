package mobileconfig

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/google/uuid"
	"howett.net/plist"
)

type DeviceCallback struct {
	UDID    string `plist:"UDID"`
	Product string `plist:"PRODUCT"`
	Version string `plist:"VERSION"`
	Serial  string `plist:"SERIAL"`
}

// BuildUDIDProfile creates an iOS Profile Service .mobileconfig payload targeting callbackURL.
// If signCert and signKey are both non-empty, it signs the profile using OpenSSL S/MIME
// so iOS shows a verified green badge instead of "未验证".
func BuildUDIDProfile(appName, orgName, callbackURL, signCert, signKey, signChain string) ([]byte, error) {
	payloadUUID := strings.ToUpper(uuid.NewString())
	rootUUID := strings.ToUpper(uuid.NewString())
	if orgName == "" {
		orgName = "App Distribution"
	}
	displayName := "获取设备 UDID"
	if appName != "" {
		displayName = fmt.Sprintf("%s - 设备授权", appName)
	}

	var escCallback, escDisplay, escOrg bytes.Buffer
	_ = xml.EscapeText(&escCallback, []byte(callbackURL))
	_ = xml.EscapeText(&escDisplay, []byte(displayName))
	_ = xml.EscapeText(&escOrg, []byte(orgName))

	xmlBody := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>PayloadContent</key>
	<dict>
		<key>URL</key>
		<string>%s</string>
		<key>DeviceAttributes</key>
		<array>
			<string>UDID</string>
			<string>IMEI</string>
			<string>ICCID</string>
			<string>VERSION</string>
			<string>SERIAL</string>
			<string>PRODUCT</string>
		</array>
	</dict>
	<key>PayloadOrganization</key>
	<string>%s</string>
	<key>PayloadDisplayName</key>
	<string>%s</string>
	<key>PayloadVersion</key>
	<integer>1</integer>
	<key>PayloadUUID</key>
	<string>%s</string>
	<key>PayloadIdentifier</key>
	<string>com.otapp.udid.%s</string>
	<key>PayloadDescription</key>
	<string>仅用于获取当前设备的 UDID 以生成专属测试安装描述文件，不会收集任何隐私数据。</string>
	<key>PayloadType</key>
	<string>Profile Service</string>
</dict>
</plist>
`, escCallback.String(), escOrg.String(), escDisplay.String(), rootUUID, payloadUUID)

	raw := []byte(xmlBody)
	if signCert == "" || signKey == "" {
		return raw, nil
	}

	args := []string{
		"smime", "-sign",
		"-signer", signCert,
		"-inkey", signKey,
		"-outform", "der",
		"-nodetach",
	}
	if signChain != "" {
		args = append(args, "-certfile", signChain)
	}
	cmd := exec.Command("openssl", args...)
	cmd.Stdin = bytes.NewReader(raw)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("openssl sign mobileconfig: %w (%s)", err, strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

// ParseCallbackPayload extracts UDID, PRODUCT, and VERSION from Apple's PKCS7-signed XML plist POST body.
func ParseCallbackPayload(body []byte) (*DeviceCallback, error) {
	start := bytes.Index(body, []byte("<?xml"))
	if start < 0 {
		start = bytes.Index(body, []byte("<plist"))
	}
	if start < 0 {
		return nil, errors.New("plist start tag not found in callback body")
	}
	endTag := []byte("</plist>")
	end := bytes.Index(body[start:], endTag)
	if end < 0 {
		return nil, errors.New("plist end tag not found in callback body")
	}
	plistBytes := body[start : start+end+len(endTag)]

	var cb DeviceCallback
	if _, err := plist.Unmarshal(plistBytes, &cb); err != nil {
		return nil, fmt.Errorf("unmarshal callback plist: %w", err)
	}
	cb.UDID = strings.TrimSpace(cb.UDID)
	if cb.UDID == "" {
		return nil, errors.New("UDID missing in callback plist")
	}
	return &cb, nil
}

// BuildOTAManifest builds the standard itms-services manifest.plist XML.
func BuildOTAManifest(ipaURL, iconURL, bundleID, version, title string) []byte {
	esc := func(s string) string {
		var b bytes.Buffer
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}

	iconAssets := ""
	if iconURL != "" {
		u := esc(iconURL)
		iconAssets = fmt.Sprintf(`
				<dict>
					<key>kind</key>
					<string>display-image</string>
					<key>url</key>
					<string>%s</string>
				</dict>
				<dict>
					<key>kind</key>
					<string>full-size-image</string>
					<key>url</key>
					<string>%s</string>
				</dict>`, u, u)
	}

	return []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>items</key>
	<array>
		<dict>
			<key>assets</key>
			<array>
				<dict>
					<key>kind</key>
					<string>software-package</string>
					<key>url</key>
					<string>%s</string>
				</dict>%s
			</array>
			<key>metadata</key>
			<dict>
				<key>bundle-identifier</key>
				<string>%s</string>
				<key>bundle-version</key>
				<string>%s</string>
				<key>kind</key>
				<string>software</string>
				<key>title</key>
				<string>%s</string>
			</dict>
		</dict>
	</array>
</dict>
</plist>
`, esc(ipaURL), iconAssets, esc(bundleID), esc(version), esc(title)))
}
