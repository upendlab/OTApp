package ipa

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"path"
	"regexp"
	"strings"

	"howett.net/plist"
)

type Metadata struct {
	Name     string
	BundleID string
	Version  string
	Build    string
	IconPNG  []byte // Clean standard PNG bytes (CgBI decoded if needed)
}

var infoPlistRegex = regexp.MustCompile(`^Payload/[^/]+\.app/Info\.plist$`)

// ParseFile extracts app metadata and the largest AppIcon (decoded to standard PNG) from an IPA file.
func ParseFile(ipaPath string) (*Metadata, error) {
	zr, err := zip.OpenReader(ipaPath)
	if err != nil {
		return nil, fmt.Errorf("open ipa zip: %w", err)
	}
	defer zr.Close()

	var (
		appDir   string
		infoFile *zip.File
		pngFiles []*zip.File
	)

	for _, f := range zr.File {
		if infoPlistRegex.MatchString(f.Name) {
			infoFile = f
			appDir = path.Dir(f.Name) + "/"
			break
		}
	}
	if infoFile == nil {
		return nil, errors.New("Info.plist not found in Payload/*.app/")
	}

	rawPlist, err := readZipFile(infoFile, 4*1024*1024)
	if err != nil {
		return nil, fmt.Errorf("read Info.plist: %w", err)
	}

	var plistData map[string]any
	if _, err := plist.Unmarshal(rawPlist, &plistData); err != nil {
		return nil, fmt.Errorf("decode Info.plist: %w", err)
	}

	name := firstNonEmpty(
		stringVal(plistData, "CFBundleDisplayName"),
		stringVal(plistData, "CFBundleName"),
		stringVal(plistData, "CFBundleExecutable"),
		"iOS App",
	)
	bundleID := stringVal(plistData, "CFBundleIdentifier")
	if bundleID == "" {
		return nil, errors.New("CFBundleIdentifier missing in Info.plist")
	}
	version := firstNonEmpty(stringVal(plistData, "CFBundleShortVersionString"), "1.0.0")
	build := firstNonEmpty(stringVal(plistData, "CFBundleVersion"), "1")

	iconPrefixes := extractIconPrefixes(plistData)

	for _, f := range zr.File {
		if !strings.HasPrefix(f.Name, appDir) {
			continue
		}
		rel := strings.TrimPrefix(f.Name, appDir)
		// Only inspect top-level PNGs inside the .app bundle to avoid matching nested bundle resources
		if strings.Contains(rel, "/") || !strings.HasSuffix(strings.ToLower(rel), ".png") {
			continue
		}
		pngFiles = append(pngFiles, f)
	}

	bestIcon := pickLargestIcon(pngFiles, iconPrefixes)

	return &Metadata{
		Name:     name,
		BundleID: bundleID,
		Version:  version,
		Build:    build,
		IconPNG:  bestIcon,
	}, nil
}

func extractIconPrefixes(plistData map[string]any) []string {
	var prefixes []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" {
			prefixes = append(prefixes, s)
		}
	}

	// CFBundleIcons -> CFBundlePrimaryIcon -> CFBundleIconFiles
	if icons, ok := plistData["CFBundleIcons"].(map[string]any); ok {
		if primary, ok := icons["CFBundlePrimaryIcon"].(map[string]any); ok {
			if files, ok := primary["CFBundleIconFiles"].([]any); ok {
				for _, item := range files {
					if s, ok := item.(string); ok {
						add(s)
					}
				}
			}
			if iconName, ok := primary["CFBundleIconName"].(string); ok {
				add(iconName)
			}
		}
	}
	if files, ok := plistData["CFBundleIconFiles"].([]any); ok {
		for _, item := range files {
			if s, ok := item.(string); ok {
				add(s)
			}
		}
	}
	if iconFile, ok := plistData["CFBundleIconFile"].(string); ok {
		add(iconFile)
	}
	add("appicon")
	return prefixes
}

func pickLargestIcon(files []*zip.File, prefixes []string) []byte {
	var (
		bestImg   image.Image
		bestScore int64
	)

	matchesPrefix := func(baseName string) bool {
		lower := strings.ToLower(baseName)
		for _, p := range prefixes {
			if strings.HasPrefix(lower, p) {
				return true
			}
		}
		return false
	}

	// Prefer files matching AppIcon / CFBundleIconFiles first; fall back to any top-level PNG if needed.
	for pass := range 2 {
		for _, f := range files {
			base := path.Base(f.Name)
			isAppIcon := matchesPrefix(base)
			if pass == 0 && !isAppIcon {
				continue
			}
			if pass == 1 && isAppIcon {
				continue
			}
			data, err := readZipFile(f, 8*1024*1024)
			if err != nil {
				continue
			}
			img, err := DecodePNG(data)
			if err != nil {
				continue
			}
			bounds := img.Bounds()
			w, h := bounds.Dx(), bounds.Dy()
			if w <= 0 || h <= 0 {
				continue
			}
			// Prefer square icons and largest pixel area
			score := int64(w) * int64(h)
			if w == h {
				score *= 2
			}
			if score > bestScore {
				bestScore = score
				bestImg = img
			}
		}
		if bestImg != nil {
			break
		}
	}

	if bestImg == nil {
		return nil
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, bestImg); err != nil {
		return nil
	}
	return buf.Bytes()
}

func readZipFile(f *zip.File, maxBytes int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, maxBytes))
}

func stringVal(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return fmt.Sprintf("%v", v)
	}
	return strings.TrimSpace(s)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
