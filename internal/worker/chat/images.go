package chat

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// isAllowedImageMIME reports whether mt is a raster image type safe to render in chat.
func isAllowedImageMIME(mt string) bool {
	switch strings.ToLower(strings.TrimSpace(strings.Split(mt, ";")[0])) {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/avif", "image/x-icon", "image/vnd.microsoft.icon":
		return true
	}
	return false
}

// imageMediaType guesses a raster image MIME type from a file path's extension.
func imageMediaType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".avif":
		return "image/avif"
	case ".ico":
		return "image/x-icon"
	}
	return ""
}

// fileURIToPath returns the local file path of a file:// URI, or "" for other schemes.
// Paths keep forward slashes so POSIX URIs stay POSIX paths on Windows while Windows
// drive URIs (file:///C:/...) still yield valid drive-letter paths (C:/...).
func fileURIToPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(strings.ToLower(raw), "file://") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return ""
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return ""
	}
	p := u.Path
	if p == "" {
		return ""
	}
	// Windows drive letter in file:///C:/...
	if len(p) >= 3 && p[0] == '/' && ((p[1] >= 'A' && p[1] <= 'Z') || (p[1] >= 'a' && p[1] <= 'z')) && p[2] == ':' {
		p = p[1:]
	}
	return p
}

// inlineImageRef builds an AgentImage from inline base64 data and/or a local file path.
// When allowInline is true and b64Data is non-empty, the bytes are decoded (up to
// protocol.ChatImageMax) and attached to Data for the hub to strip and store; oversized
// images set TooLarge instead of attaching bytes.
func inlineImageRef(mediaType, b64Data, name, path string, allowInline bool) (protocol.AgentImage, bool) {
	mt := strings.ToLower(strings.TrimSpace(strings.Split(mediaType, ";")[0]))
	if mt == "" && path != "" {
		mt = imageMediaType(path)
	}
	if name == "" && path != "" {
		name = filepath.Base(path)
	}
	b64 := strings.TrimSpace(b64Data)
	if b64 != "" && allowInline {
		approx := int64(len(b64)) * 3 / 4
		if approx > protocol.ChatImageMax+1024 {
			if mt != "" && !isAllowedImageMIME(mt) {
				return protocol.AgentImage{}, false
			}
			return protocol.AgentImage{Path: path, MediaType: mt, Name: name, Size: approx, TooLarge: true}, true
		}
		raw, err := decodeBase64Image(b64)
		if err != nil || len(raw) == 0 {
			if path != "" && (mt == "" || isAllowedImageMIME(mt)) {
				return protocol.AgentImage{Path: path, MediaType: mt, Name: name}, true
			}
			return protocol.AgentImage{}, false
		}
		if int64(len(raw)) > protocol.ChatImageMax {
			if mt != "" && !isAllowedImageMIME(mt) {
				return protocol.AgentImage{}, false
			}
			return protocol.AgentImage{Path: path, MediaType: mt, Name: name, Size: int64(len(raw)), TooLarge: true}, true
		}
		if mt == "" {
			mt = http.DetectContentType(raw)
		}
		if !isAllowedImageMIME(mt) {
			return protocol.AgentImage{}, false
		}
		sum := sha256.Sum256(raw)
		return protocol.AgentImage{
			ID:        hex.EncodeToString(sum[:8]),
			Path:      path,
			MediaType: mt,
			Name:      name,
			Size:      int64(len(raw)),
			Data:      raw,
		}, true
	}
	if path != "" && (mt == "" || isAllowedImageMIME(mt)) {
		return protocol.AgentImage{Path: path, MediaType: mt, Name: name}, true
	}
	return protocol.AgentImage{}, false
}

func decodeBase64Image(s string) ([]byte, error) {
	if strings.ContainsAny(s, "\r\n \t") {
		s = strings.NewReplacer("\r", "", "\n", "", " ", "", "\t", "").Replace(s)
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// mergeImages appends src to dst, skipping images with an ID or Path already present.
func mergeImages(dst []protocol.AgentImage, src ...protocol.AgentImage) []protocol.AgentImage {
	for _, img := range src {
		if img.ID == "" && img.Path == "" && !img.TooLarge {
			continue
		}
		dup := false
		for _, cur := range dst {
			if (img.ID != "" && cur.ID == img.ID) || (img.Path != "" && cur.Path == img.Path) {
				dup = true
				break
			}
		}
		if !dup {
			dst = append(dst, img)
		}
	}
	return dst
}

// clearImageData clears Data on every image in imgs so subsequent updates don't re-send bytes.
func clearImageData(imgs []protocol.AgentImage) {
	for i := range imgs {
		imgs[i].Data = nil
	}
}

// withAttachedFiles appends to a prompt's text the attachments an engine does not send
// inline, for the agent to read from disk.
func withAttachedFiles(text string, files []string) string {
	if len(files) == 0 {
		return text
	}
	if text != "" {
		text += "\n\n"
	}
	return text + "Attached files (read them from disk):\n- " + strings.Join(files, "\n- ")
}
