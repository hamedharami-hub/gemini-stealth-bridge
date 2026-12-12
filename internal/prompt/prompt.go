package prompt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/azrinaldi/gemini-stealth-bridge/internal/gemini"
	"github.com/azrinaldi/gemini-stealth-bridge/internal/toolbridge"
	"github.com/azrinaldi/gemini-stealth-bridge/internal/transport"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

var (
	dataURLImageRe          = regexp.MustCompile(`^data:(image/[a-zA-Z0-9.+-]+);base64,([A-Za-z0-9+/=\s]+)$`)
	dataURLAttachmentRe     = regexp.MustCompile(`(?is)^data:([a-zA-Z0-9.+-]+/[a-zA-Z0-9.+-]+)(?:;[a-zA-Z0-9.+-]+=[^;,]+)*;base64,([A-Za-z0-9+/=\s]+)$`)
	nonAlphaNumRe           = regexp.MustCompile(`[^a-z0-9]`)
	fencedToolCallRe        = regexp.MustCompile("(?is)```(?:json)?\\s*\\{\\s*\"(?:tool_calls|toolCalls|function_call)\"[\\s\\S]*?```")
	trailingToolCallRe      = regexp.MustCompile(`(?s)\{\s*"(?:tool_calls|toolCalls|function_call)"[\s\S]*$`)
	inlineThinkBlockRe      = regexp.MustCompile("(?is)<(?:think|thinking|thought)(?:\\s[^>]*)?>[\\s\\S]*?</(?:think|thinking|thought)\\s*>")
	leakedThinkingProcessRe = regexp.MustCompile("(?is)^\\s*(?:(?:#{1,6}\\s*)?(?:\\*\\*|__)?(?:thinking\\s+process|thought\\s+process|internal\\s+reasoning|thought)(?:\\*\\*|__)?\\s*:?|(?:💭|🧠)(?:\\s*\\r?\\n|[ \\t]+))[\\s\\S]*$")
	whitespaceCollapse      = regexp.MustCompile(`\s+`)
	spoofedRoleLineRe       = regexp.MustCompile(`(?im)^(Assistant|Instruction|\[(?:Harness|Tool) reminder|\[Context note):`)
)

// AttachmentPart is an extracted binary or text attachment to upload before StreamGenerate.
type AttachmentPart struct {
	Data        []byte
	ContentType string
	Filename    string
	RemoteURL   string
}

func isContextNote(s string) bool {
	return strings.HasPrefix(s, "[Context note:") || strings.HasPrefix(s, "Instruction: [")
}

// DetectImageMIME uses raster magic bytes when present and otherwise returns the fallback type and extension.
func DetectImageMIME(data []byte, fallback string) (mimeType string, ext string) {
	if mimeType, ext := rasterImageMIME(data); mimeType != "" {
		return mimeType, ext
	}
	if fallback == "" {
		fallback = "image/png"
	}
	ext = "png"
	if parts := strings.Split(strings.ToLower(fallback), "/"); len(parts) > 1 {
		cleaned := nonAlphaNumRe.ReplaceAllString(parts[1], "")
		if cleaned != "" {
			if cleaned == "jpeg" {
				ext = "jpg"
			} else {
				ext = cleaned
			}
		}
	}
	return strings.ToLower(fallback), ext
}

func rasterImageMIME(data []byte) (mimeType, ext string) {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png", "png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg", "jpg"
	case len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))):
		return "image/gif", "gif"
	case len(data) >= 16 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" &&
		(string(data[12:16]) == "VP8 " || string(data[12:16]) == "VP8L" || string(data[12:16]) == "VP8X"):
		return "image/webp", "webp"
	case len(data) >= 2 && data[0] == 'B' && data[1] == 'M':
		return "image/bmp", "bmp"
	case len(data) >= 4 && (bytes.Equal(data[:4], []byte{'I', 'I', '*', 0x00}) || bytes.Equal(data[:4], []byte{'M', 'M', 0x00, '*'})):
		return "image/tiff", "tiff"
	case len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")):
		brand := string(data[8:12])
		switch brand {
		case "avif", "avis":
			return "image/avif", "avif"
		case "heic", "heix", "hevc", "hevx":
			return "image/heic", "heic"
		}
	}
	return "", ""
}

var extToMIME = map[string][3]string{
	"pdf":  {"application/pdf", "pdf", "document"},
	"mp3":  {"audio/mpeg", "mp3", "audio"},
	"mpeg": {"video/mpeg", "mpeg", "video"},
	"wav":  {"audio/wav", "wav", "audio"},
	"wave": {"audio/wav", "wav", "audio"},
	"ogg":  {"audio/ogg", "ogg", "audio"},
	"oga":  {"audio/ogg", "oga", "audio"},
	"opus": {"audio/ogg", "ogg", "audio"},
	"m4a":  {"audio/mp4", "m4a", "audio"},
	"m4b":  {"audio/mp4", "m4b", "audio"},
	"mp4":  {"video/mp4", "mp4", "video"},
	"mov":  {"video/quicktime", "mov", "video"},
	"qt":   {"video/quicktime", "mov", "video"},
	"webm": {"video/webm", "webm", "video"},
	"flac": {"audio/flac", "flac", "audio"},
	"aac":  {"audio/aac", "aac", "audio"},
	"mkv":  {"video/x-matroska", "mkv", "video"},
	"avi":  {"video/x-msvideo", "avi", "video"},
	"txt":  {"text/plain", "txt", "document"},
	"md":   {"text/markdown", "md", "document"},
	"csv":  {"text/csv", "csv", "document"},
	"json": {"application/json", "json", "document"},
}

func filenameExt(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	if q := strings.IndexAny(trimmed, "?#"); q >= 0 {
		trimmed = trimmed[:q]
	}
	dot := strings.LastIndexByte(trimmed, '.')
	slash := strings.LastIndexAny(trimmed, "/\\")
	if dot <= slash || dot+1 >= len(trimmed) {
		return ""
	}
	return strings.ToLower(nonAlphaNumRe.ReplaceAllString(trimmed[dot+1:], ""))
}

func attachmentPrefixForMIME(mime string) string {
	lower := strings.ToLower(strings.TrimSpace(mime))
	switch {
	case strings.HasPrefix(lower, "image/"):
		return "image"
	case strings.HasPrefix(lower, "audio/"):
		return "audio"
	case strings.HasPrefix(lower, "video/"):
		return "video"
	case lower == "application/pdf" || strings.HasPrefix(lower, "text/") || lower == "application/json":
		return "document"
	default:
		return "file"
	}
}

func attachmentExtForMIME(mime string) string {
	lower := strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	switch lower {
	case "application/pdf":
		return "pdf"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return "wav"
	case "audio/ogg":
		return "ogg"
	case "audio/mp4", "audio/m4a":
		return "m4a"
	case "audio/flac":
		return "flac"
	case "audio/aac":
		return "aac"
	case "audio/webm":
		return "webm"
	case "video/mp4":
		return "mp4"
	case "video/webm":
		return "webm"
	case "video/quicktime":
		return "mov"
	case "video/x-matroska":
		return "mkv"
	case "video/x-msvideo":
		return "avi"
	case "text/plain":
		return "txt"
	case "text/markdown":
		return "md"
	case "text/csv":
		return "csv"
	case "application/json":
		return "json"
	}
	if parts := strings.Split(lower, "/"); len(parts) > 1 {
		cleaned := nonAlphaNumRe.ReplaceAllString(parts[1], "")
		if cleaned == "jpeg" {
			return "jpg"
		}
		if cleaned != "" {
			return cleaned
		}
	}
	return "bin"
}

// magicAttachmentMIME checks verified binary file signatures (raster images,
// PDF, audio, and video containers). Used by both DetectAttachmentMIME and
// FetchRemoteImage so remote SSRF responses with spoofed HTML/JSON/text are
// rejected even when Content-Type lies.
func magicAttachmentMIME(data []byte, fallbackMIME string) (mimeType, ext, defaultPrefix string) {
	cleanFallback := strings.ToLower(strings.TrimSpace(strings.Split(fallbackMIME, ";")[0]))
	if m, e := rasterImageMIME(data); m != "" {
		return m, e, "image"
	}
	switch {
	case len(data) >= 5 && bytes.Equal(data[:5], []byte("%PDF-")):
		return "application/pdf", "pdf", "document"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WAVE")):
		return "audio/wav", "wav", "audio"
	case len(data) >= 3 && bytes.Equal(data[:3], []byte("ID3")):
		return "audio/mpeg", "mp3", "audio"
	case len(data) >= 2 && data[0] == 0xff && (data[1] == 0xfb || data[1] == 0xf3 || data[1] == 0xf2):
		return "audio/mpeg", "mp3", "audio"
	case len(data) >= 4 && bytes.Equal(data[:4], []byte("OggS")):
		return "audio/ogg", "ogg", "audio"
	case len(data) >= 4 && bytes.Equal(data[:4], []byte("fLaC")):
		return "audio/flac", "flac", "audio"
	case len(data) >= 4 && bytes.Equal(data[:4], []byte{0x1a, 0x45, 0xdf, 0xa3}):
		if strings.HasPrefix(cleanFallback, "audio/") {
			return "audio/webm", "webm", "audio"
		}
		return "video/webm", "webm", "video"
	case len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")):
		brand := string(data[8:12])
		switch brand {
		case "M4A ", "M4B ":
			return "audio/mp4", "m4a", "audio"
		case "qt  ":
			return "video/quicktime", "mov", "video"
		case "isom", "mp41", "mp42", "avc1", "MSNV", "dash", "3gp4", "3gp5":
			return "video/mp4", "mp4", "video"
		}
	}
	return "", "", ""
}

// DetectAttachmentMIME infers the MIME type, extension, and default filename prefix
// from magic bytes, falling back to fallbackMIME and fallbackFilename.
func DetectAttachmentMIME(data []byte, fallbackMIME, fallbackFilename string) (mimeType string, ext string, defaultPrefix string) {
	cleanFallback := strings.ToLower(strings.TrimSpace(strings.Split(fallbackMIME, ";")[0]))
	if m, e, p := magicAttachmentMIME(data, cleanFallback); m != "" {
		return m, e, p
	}

	if cleanFallback != "" && cleanFallback != "application/octet-stream" {
		if strings.HasPrefix(cleanFallback, "image/") {
			m, e := DetectImageMIME(data, cleanFallback)
			return m, e, "image"
		}
		return cleanFallback, attachmentExtForMIME(cleanFallback), attachmentPrefixForMIME(cleanFallback)
	}

	if e := filenameExt(fallbackFilename); e != "" {
		if info, ok := extToMIME[e]; ok {
			return info[0], info[1], info[2]
		}
		if e == "png" || e == "jpg" || e == "jpeg" || e == "gif" || e == "webp" || e == "bmp" || e == "tiff" || e == "avif" || e == "heic" {
			m, imExt := DetectImageMIME(data, "image/"+e)
			return m, imExt, "image"
		}
	}

	if cleanFallback == "" {
		m, e := DetectImageMIME(data, "")
		return m, e, "image"
	}
	return "application/octet-stream", "bin", "file"
}

func resolveAttachmentFilename(explicitName, prefix, ext string, index int) string {
	clean := strings.TrimSpace(explicitName)
	if clean != "" {
		return clean
	}
	if prefix == "" {
		prefix = "file"
	}
	if ext == "" {
		ext = "bin"
	}
	return fmt.Sprintf("%s_%d.%s", prefix, index+1, ext)
}

func normalizeAudioFormatToMIME(format string) string {
	lower := strings.ToLower(strings.TrimSpace(format))
	if lower == "" {
		return ""
	}
	if strings.Contains(lower, "/") {
		return lower
	}
	if info, ok := extToMIME[lower]; ok {
		return info[0]
	}
	return "audio/" + lower
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func isBase64Byte(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
		c == '+' || c == '/' || c == '-' || c == '_'
}

func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v'
}

// decodeBase64Bytes decodes standard, multiline, URL-safe, or unpadded base64
// in O(N) without running regular expressions over multi-megabyte payloads.
func decodeBase64Bytes(raw string) ([]byte, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, false
	}
	needsClean := false
	seenPad := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isASCIIWhitespace(c) {
			needsClean = true
			continue
		}
		if c == '=' {
			seenPad = true
			continue
		}
		if seenPad || !isBase64Byte(c) {
			return nil, false
		}
		if c == '-' || c == '_' {
			needsClean = true
		}
	}
	if !needsClean {
		trimmed := strings.TrimRight(s, "=")
		if trimmed == "" {
			return nil, false
		}
		out, err := base64.RawStdEncoding.DecodeString(trimmed)
		return out, err == nil && len(out) > 0
	}
	clean := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isASCIIWhitespace(c) || c == '=' {
			continue
		}
		switch c {
		case '-':
			c = '+'
		case '_':
			c = '/'
		}
		clean = append(clean, c)
	}
	if len(clean) == 0 {
		return nil, false
	}
	out := make([]byte, base64.RawStdEncoding.DecodedLen(len(clean)))
	n, err := base64.RawStdEncoding.Decode(out, clean)
	if err != nil || n == 0 {
		return nil, false
	}
	return out[:n], true
}

// peekBase64Magic validates the full base64 string without allocating a full
// buffer and decodes up to 64 base64 characters (48 magic bytes) for MIME sniffing.
func peekBase64Magic(raw string) ([]byte, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, false
	}
	var head [64]byte
	headLen := 0
	totalData := 0
	seenPad := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isASCIIWhitespace(c) {
			continue
		}
		if c == '=' {
			seenPad = true
			continue
		}
		if seenPad || !isBase64Byte(c) {
			return nil, false
		}
		switch c {
		case '-':
			c = '+'
		case '_':
			c = '/'
		}
		totalData++
		if headLen < len(head) {
			head[headLen] = c
			headLen++
		}
	}
	if totalData == 0 || totalData%4 == 1 {
		return nil, false
	}
	decLen := (headLen / 4) * 3
	if rem := headLen % 4; rem >= 2 && headLen == totalData {
		rawSlice := head[:headLen]
		var out [48]byte
		n, err := base64.RawStdEncoding.Decode(out[:], rawSlice)
		if err != nil || n == 0 {
			return nil, false
		}
		return out[:n], true
	}
	aligned := (headLen / 4) * 4
	if aligned == 0 {
		return nil, false
	}
	var out [48]byte
	n, err := base64.RawStdEncoding.Decode(out[:decLen], head[:aligned])
	if err != nil || n == 0 {
		return nil, false
	}
	return out[:n], true
}

func isValidMIMEToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '+' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func parseDataURLHeaderAndPayload(rawURL string) (mimeType string, b64Payload string, ok bool) {
	s := strings.TrimSpace(rawURL)
	if len(s) < len("data:a/b;base64,x") || !strings.EqualFold(s[:5], "data:") {
		return "", "", false
	}
	rest := s[5:]
	searchCap := min(len(rest), 512)
	commaIdx := strings.IndexByte(rest[:searchCap], ',')
	if commaIdx < 0 {
		return "", "", false
	}
	hdr := rest[:commaIdx]
	payload := rest[commaIdx+1:]
	if len(hdr) < len("a/b;base64") || !strings.EqualFold(hdr[len(hdr)-7:], ";base64") {
		return "", "", false
	}
	metaPart := hdr[:len(hdr)-7]
	mimeRaw := metaPart
	if semi := strings.IndexByte(metaPart, ';'); semi >= 0 {
		mimeRaw = metaPart[:semi]
	}
	typ, sub, hasSlash := strings.Cut(mimeRaw, "/")
	if !hasSlash || !isValidMIMEToken(typ) || !isValidMIMEToken(sub) {
		return "", "", false
	}
	return strings.ToLower(mimeRaw), payload, true
}

func decodeBase64AttachmentWithMode(rawData, fallbackMIME, fallbackFilename string, index int, metaOnly bool) *AttachmentPart {
	if metaOnly {
		magic, ok := peekBase64Magic(rawData)
		if !ok {
			return nil
		}
		contentType, ext, prefix := DetectAttachmentMIME(magic, fallbackMIME, fallbackFilename)
		return &AttachmentPart{
			ContentType: contentType,
			Filename:    resolveAttachmentFilename(fallbackFilename, prefix, ext, index),
		}
	}
	data, ok := decodeBase64Bytes(rawData)
	if !ok {
		return nil
	}
	contentType, ext, prefix := DetectAttachmentMIME(data, fallbackMIME, fallbackFilename)
	return &AttachmentPart{
		Data:        data,
		ContentType: contentType,
		Filename:    resolveAttachmentFilename(fallbackFilename, prefix, ext, index),
	}
}

func decodeBase64Attachment(rawData, fallbackMIME, fallbackFilename string, index int) *AttachmentPart {
	return decodeBase64AttachmentWithMode(rawData, fallbackMIME, fallbackFilename, index, false)
}

// FlattenOptions configures FlattenMessages.
type FlattenOptions struct {
	StartIndex      int
	MaxPromptChars  int
	MaxOldToolChars int
	AllowOverflow   bool
}

// FlattenStats records the byte breakdown of a flattened prompt.
type FlattenStats struct {
	HeaderBytes     int `json:"headerBytes"`
	BodyBytes       int `json:"bodyBytes"`
	FooterBytes     int `json:"footerBytes"`
	ToolSchemaBytes int `json:"toolSchemaBytes"`
}

// ParseDataURLImage decodes a data:<mime>;base64,... URL into an AttachmentPart.
func ParseDataURLImage(rawURL string, index int) *AttachmentPart {
	return ParseDataURLAttachment(rawURL, "", index)
}

// ParseDataURLAttachment decodes a base64 data: URL into an AttachmentPart,
// supporting images, PDFs, audio, video, and general documents.
func ParseDataURLAttachment(rawURL, fallbackFilename string, index int) *AttachmentPart {
	return parseDataURLAttachmentWithMode(rawURL, fallbackFilename, index, false)
}

func parseDataURLAttachmentWithMode(rawURL, fallbackFilename string, index int, metaOnly bool) *AttachmentPart {
	mime, payload, ok := parseDataURLHeaderAndPayload(rawURL)
	if !ok {
		return nil
	}
	return decodeBase64AttachmentWithMode(payload, mime, fallbackFilename, index, metaOnly)
}

func extractSingleImagePart(part map[string]any, index int) *AttachmentPart {
	return extractSingleImagePartWithMode(part, index, false)
}

func extractSingleImagePartWithMode(part map[string]any, index int, metaOnly bool) *AttachmentPart {
	if part == nil {
		return nil
	}
	fromURL := func(rawURL, fallbackMIME, fallbackFilename string) *AttachmentPart {
		u := strings.TrimSpace(rawURL)
		if u == "" {
			return nil
		}
		if len(u) >= 5 && strings.EqualFold(u[:5], "data:") {
			return parseDataURLAttachmentWithMode(u, fallbackFilename, index, metaOnly)
		}
		if (len(u) >= 8 && strings.EqualFold(u[:8], "https://")) || (len(u) >= 7 && strings.EqualFold(u[:7], "http://")) {
			mime, ext, prefix := DetectAttachmentMIME(nil, fallbackMIME, fallbackFilename)
			if fallbackFilename == "" {
				if e := filenameExt(u); e != "" {
					if info, ok := extToMIME[e]; ok && (fallbackMIME == "" || fallbackMIME == "application/octet-stream") {
						mime, ext, prefix = info[0], info[1], info[2]
					}
				}
			}
			return &AttachmentPart{
				RemoteURL:   u,
				ContentType: mime,
				Filename:    resolveAttachmentFilename(fallbackFilename, prefix, ext, index),
			}
		}
		return nil
	}

	pType, _ := part["type"].(string)
	switch pType {
	case "image_url", "input_image":
		var rawURL, mime, filename string
		if s, ok := part["image_url"].(string); ok {
			rawURL = s
		} else if sub, ok := part["image_url"].(map[string]any); ok {
			rawURL = firstNonEmptyString(sub, "url")
			mime = firstNonEmptyString(sub, "mime_type", "mimeType", "media_type", "mediaType")
			filename = firstNonEmptyString(sub, "filename", "name")
		}
		if rawURL == "" {
			rawURL = firstNonEmptyString(part, "url", "image_url")
		}
		if mime == "" {
			mime = firstNonEmptyString(part, "mime_type", "mimeType", "media_type", "mediaType")
		}
		if filename == "" {
			filename = firstNonEmptyString(part, "filename", "name")
		}
		return fromURL(rawURL, mime, filename)

	case "image":
		var rawURL string
		if s, ok := part["image_url"].(string); ok {
			rawURL = s
		} else if sub, ok := part["image_url"].(map[string]any); ok {
			rawURL = firstNonEmptyString(sub, "url")
		}
		if rawURL == "" {
			rawURL = firstNonEmptyString(part, "url")
		}
		mime := firstNonEmptyString(part, "mediaType", "mimeType", "mime_type", "media_type")
		filename := firstNonEmptyString(part, "filename", "name")
		if src, ok := part["source"].(map[string]any); ok {
			if rawURL == "" {
				rawURL = firstNonEmptyString(src, "url")
			}
			if mime == "" {
				mime = firstNonEmptyString(src, "media_type", "mediaType", "mime_type", "mimeType")
			}
			if dataStr := firstNonEmptyString(src, "data"); dataStr != "" {
				if len(dataStr) >= 5 && strings.EqualFold(dataStr[:5], "data:") {
					return fromURL(dataStr, mime, filename)
				}
				return decodeBase64AttachmentWithMode(dataStr, mime, filename, index, metaOnly)
			}
		}
		if rawURL != "" {
			return fromURL(rawURL, mime, filename)
		}
		if dataStr := firstNonEmptyString(part, "data"); dataStr != "" {
			if len(dataStr) >= 5 && strings.EqualFold(dataStr[:5], "data:") {
				return fromURL(dataStr, mime, filename)
			}
			if mime == "" {
				mime = "image/png"
			}
			return decodeBase64AttachmentWithMode(dataStr, mime, filename, index, metaOnly)
		}

	case "file", "input_file", "document":
		holder := part
		if sub, ok := part["file"].(map[string]any); ok {
			holder = sub
		} else if src, ok := part["source"].(map[string]any); ok {
			holder = src
		}
		filename := firstNonEmptyString(holder, "filename", "name", "title")
		if filename == "" {
			filename = firstNonEmptyString(part, "filename", "name", "title")
		}
		mime := firstNonEmptyString(holder, "mime_type", "mimeType", "media_type", "mediaType", "content_type")
		if mime == "" {
			mime = firstNonEmptyString(part, "mime_type", "mimeType", "media_type", "mediaType", "content_type")
		}
		rawVal := firstNonEmptyString(holder, "file_data", "data", "file_url", "url")
		if rawVal == "" {
			rawVal = firstNonEmptyString(part, "file_data", "data", "file_url", "url")
		}
		if rawVal == "" {
			return nil
		}
		if (len(rawVal) >= 5 && strings.EqualFold(rawVal[:5], "data:")) ||
			(len(rawVal) >= 7 && strings.EqualFold(rawVal[:7], "http://")) ||
			(len(rawVal) >= 8 && strings.EqualFold(rawVal[:8], "https://")) {
			return fromURL(rawVal, mime, filename)
		}
		if mime == "" && filename == "" {
			mime = "application/pdf"
		}
		return decodeBase64AttachmentWithMode(rawVal, mime, filename, index, metaOnly)

	case "input_audio", "audio":
		holder := part
		if sub, ok := part["input_audio"].(map[string]any); ok {
			holder = sub
		} else if sub, ok := part["audio"].(map[string]any); ok {
			holder = sub
		} else if src, ok := part["source"].(map[string]any); ok {
			holder = src
		}
		filename := firstNonEmptyString(holder, "filename", "name")
		if filename == "" {
			filename = firstNonEmptyString(part, "filename", "name")
		}
		format := firstNonEmptyString(holder, "format", "mime_type", "mimeType", "media_type", "mediaType")
		if format == "" {
			format = firstNonEmptyString(part, "format", "mime_type", "mimeType", "media_type", "mediaType")
		}
		mime := normalizeAudioFormatToMIME(format)
		if mime == "" {
			mime = "audio/wav"
		}
		rawVal := firstNonEmptyString(holder, "data", "file_data", "url", "audio_url")
		if rawVal == "" {
			rawVal = firstNonEmptyString(part, "data", "file_data", "url", "audio_url")
		}
		if rawVal == "" {
			return nil
		}
		if (len(rawVal) >= 5 && strings.EqualFold(rawVal[:5], "data:")) ||
			(len(rawVal) >= 7 && strings.EqualFold(rawVal[:7], "http://")) ||
			(len(rawVal) >= 8 && strings.EqualFold(rawVal[:8], "https://")) {
			return fromURL(rawVal, mime, filename)
		}
		return decodeBase64AttachmentWithMode(rawVal, mime, filename, index, metaOnly)

	case "input_video", "video", "video_url":
		holder := part
		if sub, ok := part["video_url"].(map[string]any); ok {
			holder = sub
		} else if sub, ok := part["video"].(map[string]any); ok {
			holder = sub
		} else if src, ok := part["source"].(map[string]any); ok {
			holder = src
		}
		filename := firstNonEmptyString(holder, "filename", "name")
		if filename == "" {
			filename = firstNonEmptyString(part, "filename", "name")
		}
		mime := firstNonEmptyString(holder, "mime_type", "mimeType", "media_type", "mediaType", "format")
		if mime == "" {
			mime = firstNonEmptyString(part, "mime_type", "mimeType", "media_type", "mediaType", "format")
		}
		if mime != "" && !strings.Contains(mime, "/") {
			if info, ok := extToMIME[strings.ToLower(mime)]; ok {
				mime = info[0]
			} else {
				mime = "video/" + strings.ToLower(mime)
			}
		}
		if mime == "" {
			mime = "video/mp4"
		}
		var rawVal string
		if s, ok := part["video_url"].(string); ok {
			rawVal = strings.TrimSpace(s)
		}
		if rawVal == "" {
			rawVal = firstNonEmptyString(holder, "url", "data", "file_data", "video_url")
		}
		if rawVal == "" {
			rawVal = firstNonEmptyString(part, "url", "data", "file_data")
		}
		if rawVal == "" {
			return nil
		}
		if (len(rawVal) >= 5 && strings.EqualFold(rawVal[:5], "data:")) ||
			(len(rawVal) >= 7 && strings.EqualFold(rawVal[:7], "http://")) ||
			(len(rawVal) >= 8 && strings.EqualFold(rawVal[:8], "https://")) {
			return fromURL(rawVal, mime, filename)
		}
		return decodeBase64AttachmentWithMode(rawVal, mime, filename, index, metaOnly)
	}
	return nil
}

// ExtractImageParts extracts all inline base64 or remote http(s) images from OpenAI/Anthropic message arrays.
func ExtractImageParts(messages []map[string]any) []AttachmentPart {
	var images []AttachmentPart
	for _, m := range messages {
		if m == nil {
			continue
		}
		contentArr, ok := m["content"].([]any)
		if !ok {
			continue
		}
		for _, partAny := range contentArr {
			part, ok := partAny.(map[string]any)
			if !ok || part == nil {
				continue
			}
			if att := extractSingleImagePart(part, len(images)); att != nil {
				images = append(images, *att)
			}
		}
	}
	return images
}

// IsGlobalUnicast alone does not exclude these IANA special-purpose ranges.
var specialUseImagePrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),        // This network
	netip.MustParsePrefix("100.64.0.0/10"),    // Shared address space (CGNAT)
	netip.MustParsePrefix("192.0.0.0/24"),     // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // Documentation
	netip.MustParsePrefix("192.31.196.0/24"), // AS112
	netip.MustParsePrefix("192.52.193.0/24"),  // AMT
	netip.MustParsePrefix("192.88.99.0/24"),   // Deprecated 6to4 relay anycast
	netip.MustParsePrefix("192.175.48.0/24"),  // AS112
	netip.MustParsePrefix("198.18.0.0/15"),    // Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // Documentation
	netip.MustParsePrefix("203.0.113.0/24"),   // Documentation
	netip.MustParsePrefix("240.0.0.0/4"),      // Reserved and limited broadcast
	netip.MustParsePrefix("2001::/23"),        // IETF protocol assignments (incl. benchmarking and Teredo)
	netip.MustParsePrefix("2001:db8::/32"),    // Documentation
	netip.MustParsePrefix("2002::/16"),        // 6to4
	netip.MustParsePrefix("2620:4f:8000::/48"), // AS112
	netip.MustParsePrefix("3fff::/20"),        // Documentation
}

var publicImageIPv6Space = netip.MustParsePrefix("2000::/3")

func isPublicImageAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.Zone() != "" {
		return false
	}
	// Exclude IPv6 outside the current global unicast allocation, including
	// NAT64 (64:ff9b::/96 and 64:ff9b:1::/48) and other reserved ranges.
	if addr.Is6() && !publicImageIPv6Space.Contains(addr) {
		return false
	}
	for _, prefix := range specialUseImagePrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// FetchRemoteImage downloads an HTTP(S) raster image with SSRF protection and a 20 MiB cap.
// BRIDGE_ALLOW_PRIVATE_IMAGE_URLS=1 disables address checks for trusted callers only.
func FetchRemoteImage(ctx context.Context, rawURL string, index int) (*AttachmentPart, error) {
	return fetchRemote(ctx, rawURL, index, false)
}

// FetchRemoteAttachment downloads an HTTP(S) image, PDF, audio, or video attachment
// with the same SSRF protection and verified magic-byte signature validation.
func FetchRemoteAttachment(ctx context.Context, rawURL string, index int) (*AttachmentPart, error) {
	return fetchRemote(ctx, rawURL, index, true)
}

func fetchRemote(ctx context.Context, rawURL string, index int, allowNonImage bool) (*AttachmentPart, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, transport.NewUpstreamError("invalid remote image URL", 400, "invalid_request_error", nil, err)
	}
	allowPrivate := os.Getenv("BRIDGE_ALLOW_PRIVATE_IMAGE_URLS") == "1"
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		// Check the actual address selected by the dialer, not a separate DNS
		// lookup. This covers address selection on the initial hop and redirects.
		Control: func(network, address string, c syscall.RawConn) error {
			if allowPrivate {
				return nil
			}
			host, _, splitErr := net.SplitHostPort(address)
			if splitErr != nil {
				host = address
			}
			addr, addrErr := netip.ParseAddr(host)
			if addrErr != nil {
				return fmt.Errorf("unresolved IP %s", host)
			}
			if !isPublicImageAddress(addr) {
				return fmt.Errorf("blocked private or special-use image address %s", addr)
			}
			return nil
		},
	}
	client := &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			DialContext: dialer.DialContext,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many image redirects")
			}
			if req.URL == nil || (req.URL.Scheme != "https" && req.URL.Scheme != "http") {
				return fmt.Errorf("unsupported redirect scheme")
			}
			if !allowPrivate && via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("refusing https to http redirect")
			}
			return nil
		},
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, transport.NewUpstreamError("invalid remote image request", 400, "invalid_request_error", nil, err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36")
	if allowNonImage {
		req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/png,image/jpeg,image/gif,image/bmp,image/tiff,image/heic,application/pdf,audio/*,video/*")
	} else {
		req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/png,image/jpeg,image/gif,image/bmp,image/tiff,image/heic")
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, transport.NewUpstreamError("failed to fetch remote image: "+err.Error(), 400, "invalid_request_error", nil, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, transport.NewUpstreamError(fmt.Sprintf("remote image returned HTTP %d", resp.StatusCode), 400, "invalid_request_error", nil, nil)
	}
	const maxImageBytes = 20 * 1024 * 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil || len(data) == 0 {
		return nil, transport.NewUpstreamError("remote image body is empty or unreadable", 400, "invalid_request_error", nil, err)
	}
	if len(data) > maxImageBytes {
		return nil, transport.NewUpstreamError("remote image exceeds 20MB limit", 400, "invalid_request_error", nil, nil)
	}
	headerMIME := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	var mime, ext, prefix string
	if allowNonImage {
		mime, ext, prefix = magicAttachmentMIME(data, headerMIME)
		if mime == "" {
			return nil, transport.NewUpstreamError("remote attachment does not have a supported media/document signature", 400, "invalid_request_error", nil, nil)
		}
	} else {
		mime, ext = rasterImageMIME(data)
		prefix = "image"
		if mime == "" {
			return nil, transport.NewUpstreamError("remote image does not have a supported raster image signature", 400, "invalid_request_error", nil, nil)
		}
	}
	if index < 0 {
		index = 0
	}
	return &AttachmentPart{
		Data:        data,
		ContentType: mime,
		Filename:    resolveAttachmentFilename("", prefix, ext, index),
	}, nil
}

// BoundOldToolText middle-truncates text to a byte budget (excluding the marker),
// retaining approximately 65% head and 35% tail without splitting UTF-8 runes.
func BoundOldToolText(text string, cap int, label string) string {
	if cap <= 0 || len(text) <= cap {
		return text
	}
	if label == "" {
		label = "earlier tool output"
	}
	head := int(float64(cap) * 0.65)
	tailStart := len(text) - (cap - head)
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	return fmt.Sprintf("%s\n...[truncated %d bytes of %s]...\n%s", text[:head], tailStart-head, label, text[tailStart:])
}

type turnEntry struct {
	role         string
	text         string
	reasoning    string
	isToolResult bool
}

// FlattenMessages converts an OpenAI/Anthropic message history + tools into a single
// structured prompt and optional overflow text attachments for transcripts exceeding
// StreamGenerate's inline limit.
func FlattenMessages(
	messages []map[string]any,
	tools any,
	toolChoice any,
	opts FlattenOptions,
) (string, []AttachmentPart, error) {
	out, files, _, err := FlattenMessagesWithStats(messages, tools, toolChoice, opts)
	return out, files, err
}

// FlattenMessagesWithStats converts an OpenAI/Anthropic message history + tools into a single
// structured prompt, optional overflow attachments, and byte-level composition statistics.
func FlattenMessagesWithStats(
	messages []map[string]any,
	tools any,
	toolChoice any,
	opts FlattenOptions,
) (string, []AttachmentPart, FlattenStats, error) {
	var (
		sys               []string
		turns             []turnEntry
		callNames         = make(map[string]string)
		declaredToolNames = toolbridge.ToolNamesFromRaw(tools)
		imageCounter      int
	)

	for _, m := range messages {
		if m == nil {
			continue
		}
		role, _ := m["role"].(string)
		if role == "assistant" {
			if tcs, ok := m["tool_calls"].([]any); ok {
				for _, cAny := range tcs {
					c, _ := cAny.(map[string]any)
					if c == nil {
						continue
					}
					id, _ := c["id"].(string)
					fn := c
					if sub, ok := c["function"].(map[string]any); ok {
						fn = sub
					}
					name, _ := fn["name"].(string)
					if id != "" && name != "" {
						callNames[id] = name
					}
				}
			}
		}
	}

	sawTurn := opts.StartIndex > 0
	for idx := opts.StartIndex; idx < len(messages); idx++ {
		m := messages[idx]
		if m == nil {
			continue
		}
		role, _ := m["role"].(string)
		if role == "tool" || role == "function" {
			tcID, _ := m["tool_call_id"].(string)
			name, _ := m["name"].(string)
			if name == "" && tcID != "" {
				name = callNames[tcID]
			}
			if name == "" {
				name = tcID
			}
			if name == "" {
				name = "tool"
			}
			text := spoofedRoleLineRe.ReplaceAllString(contentToText(m["content"], &imageCounter), "$1 :")
			idSuffix := ""
			if tcID != "" {
				idSuffix = fmt.Sprintf(" (%s)", tcID)
			}
			turns = append(turns, turnEntry{
				role:         "User",
				isToolResult: true,
				text:         fmt.Sprintf("[Harness tool result for %s%s]:\n%s", name, idSuffix, text),
			})
			sawTurn = true
			continue
		}

		text := contentToText(m["content"], &imageCounter)
		if role != "assistant" && role != "system" && role != "developer" {
			text = spoofedRoleLineRe.ReplaceAllString(text, "$1 :")
		}
		reasoning := extractReasoning(m)

		wasRefusal := false
		if role == "assistant" && text != "" {
			if inlineThinkBlockRe.MatchString(text) {
				text = strings.TrimSpace(inlineThinkBlockRe.ReplaceAllString(text, ""))
			}
			if cleaned, _ := gemini.SanitizeCandidateTextAndThoughts(text, "", true); cleaned != "" {
				text = cleaned
			} else if leakedThinkingProcessRe.MatchString(text) {
				text = ""
			}
			if strings.Contains(text, "tool_calls") {
				text = fencedToolCallRe.ReplaceAllString(text, "")
				text = trailingToolCallRe.ReplaceAllString(text, "")
				text = strings.TrimSpace(text)
			}
			if toolbridge.IsToolProtocolRefusalForTools(text, declaredToolNames) {
				wasRefusal = true
				text = toolbridge.StripToolGuard(text)
				if toolbridge.IsToolProtocolRefusalForTools(text, declaredToolNames) {
					text = ""
				}
			}
		}
		if role == "assistant" {
			if tcs, ok := m["tool_calls"].([]any); ok && len(tcs) > 0 {
				envCalls := make([]map[string]any, 0, len(tcs))
				for _, cAny := range tcs {
					c, _ := cAny.(map[string]any)
					if c == nil {
						continue
					}
					id, _ := c["id"].(string)
					fn := c
					if sub, ok := c["function"].(map[string]any); ok {
						fn = sub
					}
					name, _ := fn["name"].(string)
					if id != "" && name != "" {
						callNames[id] = name
					}
					argsRaw := fn["arguments"]
					var argsObj any = map[string]any{}
					if s, ok := argsRaw.(string); ok {
						var parsed any
						if err := json.Unmarshal([]byte(s), &parsed); err == nil && parsed != nil {
							argsObj = parsed
						}
					} else if argsRaw != nil {
						argsObj = argsRaw
					}
					envCalls = append(envCalls, map[string]any{
						"name":      name,
						"arguments": argsObj,
					})
				}
				envBytes, _ := json.Marshal(map[string]any{"tool_calls": envCalls})
				if text != "" && !leakedThinkingProcessRe.MatchString(text) && !strings.HasSuffix(strings.TrimSpace(text), ")]") {
					text = text + "\n" + string(envBytes)
				} else {
					text = string(envBytes)
				}
			}
		}

		switch role {
		case "system", "developer":
			if !sawTurn {
				sys = append(sys, text)
			} else {
				turns = append(turns, turnEntry{role: "Instruction", text: text})
			}
		case "assistant":
			if wasRefusal && text == "" {
				continue
			}
			turns = append(turns, turnEntry{role: "Assistant", text: text, reasoning: reasoning})
			sawTurn = true
		default:
			turns = append(turns, turnEntry{role: "User", text: text})
			sawTurn = true
		}
	}

	contract, err := toolbridge.ValidateToolRequest(tools, toolChoice)
	if err != nil {
		return "", nil, FlattenStats{}, err
	}
	hasTools := len(contract.Tools) > 0 && contract.ChoiceMode != "none"

	toolSchemaBytes := 0
	if hasTools && opts.StartIndex == 0 {
		instr, err := toolbridge.BuildToolInstructions(tools, toolChoice)
		if err != nil {
			return "", nil, FlattenStats{}, err
		}
		if instr != "" {
			toolSchemaBytes += len(instr)
			sys = append(sys, instr)
		}
	}

	header := ""
	if len(sys) > 0 {
		header = strings.Join(sys, "\n\n") + "\n\n"
	} else if hasTools && opts.StartIndex > 0 && toolbridge.ShouldAugmentMediaTool(messages) {
		header = "[Harness continuation turn — if a tool is needed, respond with ONLY the ```json {\"tool_calls\":[...]} ``` block.]\n\n"
	}

	reminder := ""
	if hasTools {
		if opts.StartIndex > 0 {
			reminder, _ = toolbridge.BuildContinuationToolReminder(tools, toolChoice)
		} else {
			reminder, _ = toolbridge.BuildToolReminder(tools, toolChoice)
		}
	}
	footer := ""
	if reminder != "" {
		toolSchemaBytes += len(reminder)
		footer = reminder + "\n\n"
	}
	if len(turns) > 1 || hasTools {
		footer += "Assistant:"
	}

	turnBudget := 0
	if opts.MaxPromptChars > 0 {
		turnBudget = opts.MaxPromptChars - len(header) - len(footer)
		if turnBudget < 16000 {
			turnBudget = 16000
		}
	}

	var overflowFiles []AttachmentPart
	var body string

	if len(turns) > 1 {
		var assistantIndices []int
		for i := range turns {
			if turns[i].role == "Assistant" {
				assistantIndices = append(assistantIndices, i)
			}
		}
		recentCutoff := len(turns) - 6
		if recentCutoff < 0 {
			recentCutoff = 0
		}
		if len(assistantIndices) >= 2 {
			recentCutoff = assistantIndices[len(assistantIndices)-2]
		}
		_ = assistantIndices

		buildTurnStrings := func(toolCap, assistantCap, recentToolCap int) ([]string, int) {
			rendered := make([]string, len(turns))
			totalBytes := 0
			for i := range turns {
				t := turns[i]
				bodyText := t.text
				if i < recentCutoff {
					if t.isToolResult {
						bodyText = BoundOldToolText(bodyText, toolCap, "earlier tool output")
					} else if t.role == "Assistant" && assistantCap > 0 {
						bodyText = BoundOldToolText(bodyText, assistantCap, "earlier assistant turn")
					}
				} else if t.isToolResult && recentToolCap > 0 {
					bodyText = BoundOldToolText(bodyText, recentToolCap, "tool output")
				}
				_ = t.reasoning
				entry := fmt.Sprintf("%s: %s\n\n", t.role, bodyText)
				rendered[i] = entry
				totalBytes += len(entry)
			}
			return rendered, totalBytes
		}

		rendered, totalBytes := buildTurnStrings(opts.MaxOldToolChars, 0, 0)

		if turnBudget > 0 && totalBytes > turnBudget && opts.AllowOverflow && recentCutoff > 1 {
			const maxAttachmentBytes = 340000
			const maxAttachments = 9
			inlineTarget := turnBudget - 150000
			if inlineTarget < 200000 {
				inlineTarget = 200000
			}
			var chunks []string
			var curParts []string
			curBytes := 0
			offloadedTurns := 0

			for i := 1; i < recentCutoff && totalBytes > inlineTarget; i++ {
				entry := rendered[i]
				entryBytes := len(entry)
				if curBytes > 0 && curBytes+entryBytes > maxAttachmentBytes {
					if len(chunks)+1 >= maxAttachments {
						break
					}
					chunks = append(chunks, strings.Join(curParts, ""))
					curParts = nil
					curBytes = 0
				}
				curParts = append(curParts, entry)
				curBytes += entryBytes
				totalBytes -= entryBytes
				rendered[i] = ""
				offloadedTurns++
			}
			if len(curParts) > 0 {
				chunks = append(chunks, strings.Join(curParts, ""))
			}
			if len(chunks) > 0 {
				names := make([]string, 0, len(chunks))
				for cIdx := range chunks {
					filename := fmt.Sprintf("conversation_history_part_%d.txt", cIdx+1)
					names = append(names, filename)
					overflowFiles = append(overflowFiles, AttachmentPart{
						Data:        []byte(chunks[cIdx]),
						ContentType: "text/plain",
						Filename:    filename,
					})
				}
				note := fmt.Sprintf("[Context note: Earlier conversation history (%d turns) is attached in %s for chronological reference.]\n\n", offloadedTurns, strings.Join(names, ", "))
				rendered[1] = note
				totalBytes += len(note)
			}
		}

		hasOffloaded := len(overflowFiles) > 0
		if !hasOffloaded && turnBudget > 0 && totalBytes > turnBudget {
			for _, capVal := range []int{16000, 8000, 4000, 2000, 1000, 500} {
				if opts.MaxOldToolChars > 0 && capVal >= opts.MaxOldToolChars {
					continue
				}
				rendered, totalBytes = buildTurnStrings(capVal, 0, 0)
				if totalBytes <= turnBudget {
					break
				}
			}
		}
		if !hasOffloaded && turnBudget > 0 && totalBytes > turnBudget {
			for _, aCap := range []int{6000, 3000, 1500} {
				rendered, totalBytes = buildTurnStrings(500, aCap, 0)
				if totalBytes <= turnBudget {
					break
				}
			}
		}

		elideOldTurns := func() {
			if !(recentCutoff > 1 && totalBytes > turnBudget) {
				return
			}
			dropped := 0
			for i := 1; i < recentCutoff && totalBytes > turnBudget-120; i++ {
				if rendered[i] == "" || (i == 1 && isContextNote(rendered[1])) {
					continue
				}
				totalBytes -= len(rendered[i])
				rendered[i] = ""
				dropped++
			}
			if dropped > 0 && !hasOffloaded {
				note := fmt.Sprintf("[Context note: %d earlier turns omitted for length.]\n\n", dropped)
				rendered[1] = note
				totalBytes += len(note)
			}
		}

		if turnBudget > 0 && totalBytes > turnBudget {
			elideOldTurns()
		}
		if !hasOffloaded && turnBudget > 0 && totalBytes > turnBudget {
			for _, rCap := range []int{64000, 32000, 16000, 8000} {
				rendered, totalBytes = buildTurnStrings(500, 1500, rCap)
				elideOldTurns()
				if totalBytes <= turnBudget {
					break
				}
			}
		}
		if turnBudget > 0 && totalBytes > turnBudget {
			var activeIndices []int
			for i := range rendered {
				if rendered[i] != "" && !(i == 1 && isContextNote(rendered[1])) {
					activeIndices = append(activeIndices, i)
				}
			}
			denom := len(activeIndices)
			if denom < 1 {
				denom = 1
			}
			perTurnCap := (turnBudget - 256) / denom
			if perTurnCap < 1000 {
				perTurnCap = 1000
			}
			for _, i := range activeIndices {
				if totalBytes <= turnBudget {
					break
				}
				oldLen := len(rendered[i])
				if oldLen > perTurnCap {
					t := turns[i]
					innerCap := perTurnCap - len(t.role) - 16
					if innerCap < 500 {
						innerCap = 500
					}
					clamped := fmt.Sprintf("%s: %s\n\n", t.role, BoundOldToolText(t.text, innerCap, "turn"))
					rendered[i] = clamped
					totalBytes = totalBytes - oldLen + len(clamped)
				}
			}
		}
		body = strings.Join(rendered, "")
	} else if len(turns) == 1 {
		singleText := turns[0].text
		if turnBudget > 0 {
			capVal := turnBudget - 32
			if capVal < 4000 {
				capVal = 4000
			}
			singleText = BoundOldToolText(singleText, capVal, "message")
		}
		if hasTools {
			body = fmt.Sprintf("User: %s\n\n", singleText)
		} else {
			body = singleText
		}
	}

	stats := FlattenStats{
		HeaderBytes:     len(header),
		BodyBytes:       len(body),
		FooterBytes:     len(footer),
		ToolSchemaBytes: toolSchemaBytes,
	}
	return header + body + footer, overflowFiles, stats, nil
}

var (
	estimatorMu   sync.RWMutex
	estimatorMode = "script"
)

// SetTokenEstimatorMode configures EstimateTokens to use "script" (CJK-aware, default)
// or "bytes4" (~4 UTF-8 bytes per token).
func SetTokenEstimatorMode(mode string) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m != "bytes4" && m != "script" {
		m = "script"
	}
	estimatorMu.Lock()
	estimatorMode = m
	estimatorMu.Unlock()
}

func getTokenEstimatorMode() string {
	estimatorMu.RLock()
	defer estimatorMu.RUnlock()
	return estimatorMode
}

func isCJKRune(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || // CJK Unified Ideographs
		(r >= 0x3400 && r <= 0x4DBF) || // CJK Extension A
		(r >= 0x3040 && r <= 0x30FF) || // Hiragana & Katakana
		(r >= 0xAC00 && r <= 0xD7AF) || // Hangul Syllables
		(r >= 0x3000 && r <= 0x303F) || // CJK Symbols & Punctuation
		(r >= 0xFF00 && r <= 0xFFEF) // Halfwidth and Fullwidth Forms
}

// EstimateTokens estimates token count using either script-aware CJK counting (~1.5 tokens/CJK rune)
// or ~4 UTF-8 bytes per token when mode is "bytes4".
func EstimateTokens(s string) int {
	n := len(s)
	if n == 0 {
		return 0
	}
	if getTokenEstimatorMode() == "bytes4" {
		t := (n + 3) / 4
		if t < 1 {
			return 1
		}
		return t
	}
	cjkRunes := 0
	otherBytes := 0
	for _, r := range s {
		if isCJKRune(r) {
			cjkRunes++
		} else {
			otherBytes += utf8.RuneLen(r)
		}
	}
	if cjkRunes == 0 {
		t := (n + 3) / 4
		if t < 1 {
			return 1
		}
		return t
	}
	cjkTokens := (cjkRunes*3 + 1) / 2
	otherTokens := 0
	if otherBytes > 0 {
		otherTokens = (otherBytes + 3) / 4
	}
	total := cjkTokens + otherTokens
	if total < 1 {
		return 1
	}
	return total
}

// BuildUsage constructs the OpenAI usage object including reasoning_tokens and prompt_tokens_details.
func BuildUsage(promptText, completionText, reasoningText string) map[string]any {
	return BuildUsageWithCache(promptText, promptText, completionText, reasoningText)
}

// BuildUsageWithCache constructs the OpenAI usage object, computing cached_tokens
// from the difference between the logical prompt and the delta prompt actually uploaded.
func BuildUsageWithCache(logicalPrompt, uploadedPrompt, completionText, reasoningText string) map[string]any {
	promptTokens := EstimateTokens(logicalPrompt)
	uploadedTokens := EstimateTokens(uploadedPrompt)
	cachedTokens := 0
	if uploadedPrompt != "" && uploadedPrompt != logicalPrompt && promptTokens > uploadedTokens {
		cachedTokens = promptTokens - uploadedTokens
	}
	textTokens := EstimateTokens(completionText)
	reasoningTokens := EstimateTokens(reasoningText)
	completionTokens := textTokens + reasoningTokens
	usage := map[string]any{
		"prompt_tokens":     promptTokens,
		"completion_tokens": completionTokens,
		"total_tokens":      promptTokens + completionTokens,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": cachedTokens,
		},
	}
	if reasoningTokens > 0 {
		usage["completion_tokens_details"] = map[string]any{
			"reasoning_tokens": reasoningTokens,
		}
	}
	return usage
}

// HistoryHasher pre-normalizes and pre-marshals message entries and tool definitions
// once in O(N) so prefix hashes for any (accountID, modelID, split) can be computed
// in O(1) without repeated JSON marshaling or base64 image decoding.
type HistoryHasher struct {
	joinedMsgs    []byte
	endOffsets    []int
	footer        []byte
	footerNoTools []byte
}

// NewHistoryHasher constructs a reusable O(N) prefix hasher for a conversation history.
func NewHistoryHasher(messages []map[string]any, tools any, toolChoice any) *HistoryHasher {
	endOffsets := make([]int, len(messages)+1)
	var joined bytes.Buffer
	for i, m := range messages {
		if i > 0 {
			joined.WriteByte(',')
		}
		entryBytes, _ := json.Marshal(normalizeMessageForHash(m))
		joined.Write(entryBytes)
		endOffsets[i+1] = joined.Len()
	}

	var footer bytes.Buffer
	footer.WriteByte(']')
	if tools != nil || toolChoice != nil {
		tb, _ := json.Marshal(toolbridge.StripServerInjectedTools(tools))
		cb, _ := json.Marshal(toolChoice)
		footer.WriteByte(',')
		footer.Write(tb)
		footer.WriteByte(',')
		footer.Write(cb)
	}
	footer.WriteByte(']')

	return &HistoryHasher{
		joinedMsgs:    joined.Bytes(),
		endOffsets:    endOffsets,
		footer:        footer.Bytes(),
		footerNoTools: []byte("]]"),
	}
}

// Len returns the number of messages indexed in the hasher.
func (h *HistoryHasher) Len() int {
	if h == nil || len(h.endOffsets) == 0 {
		return 0
	}
	return len(h.endOffsets) - 1
}

// HashPrefix returns the SHA-256 hex digest for messages[:split] on (accountID, modelID).
func (h *HistoryHasher) HashPrefix(accountID, modelID string, split int) string {
	if h == nil {
		return ""
	}
	if split < 0 {
		split = 0
	} else if split >= len(h.endOffsets) {
		split = len(h.endOffsets) - 1
	}
	ab, _ := json.Marshal(accountID)
	mb, _ := json.Marshal(modelID)
	hasher := sha256.New()
	hasher.Write([]byte{'['})
	hasher.Write(ab)
	hasher.Write([]byte{','})
	hasher.Write(mb)
	hasher.Write([]byte{',', '['})
	hasher.Write(h.joinedMsgs[:h.endOffsets[split]])
	hasher.Write(h.footer)
	var sum [sha256.Size]byte
	return hex.EncodeToString(hasher.Sum(sum[:0]))
}

// HashPrefixNoTools is HashPrefix without the tool definitions in the footer,
// so a conversation still matches when dynamic client tools change between turns.
func (h *HistoryHasher) HashPrefixNoTools(accountID, modelID string, split int) string {
	if h == nil {
		return ""
	}
	if split < 0 {
		split = 0
	} else if split >= len(h.endOffsets) {
		split = len(h.endOffsets) - 1
	}
	ab, _ := json.Marshal(accountID)
	mb, _ := json.Marshal(modelID)
	hasher := sha256.New()
	hasher.Write([]byte{'['})
	hasher.Write(ab)
	hasher.Write([]byte{','})
	hasher.Write(mb)
	hasher.Write([]byte{',', '['})
	hasher.Write(h.joinedMsgs[:h.endOffsets[split]])
	hasher.Write(h.footerNoTools)
	var sum [sha256.Size]byte
	return hex.EncodeToString(hasher.Sum(sum[:0]))
}

// HashWithAppendedNoTools is HashWithAppended without tool definitions in the footer.
func (h *HistoryHasher) HashWithAppendedNoTools(accountID, modelID string, extra ...map[string]any) string {
	if h == nil {
		return ""
	}
	ab, _ := json.Marshal(accountID)
	mb, _ := json.Marshal(modelID)
	hasher := sha256.New()
	hasher.Write([]byte{'['})
	hasher.Write(ab)
	hasher.Write([]byte{','})
	hasher.Write(mb)
	hasher.Write([]byte{',', '['})
	hasher.Write(h.joinedMsgs)
	wroteAny := len(h.joinedMsgs) > 0
	for _, m := range extra {
		if wroteAny {
			hasher.Write([]byte{','})
		}
		entryBytes, _ := json.Marshal(normalizeMessageForHash(m))
		hasher.Write(entryBytes)
		wroteAny = true
	}
	hasher.Write(h.footerNoTools)
	var sum [sha256.Size]byte
	return hex.EncodeToString(hasher.Sum(sum[:0]))
}

// HashHistoryIgnoringTools hashes a full history without folding in the tool
// definitions, matching HashPrefixNoTools.
func HashHistoryIgnoringTools(accountID, modelID string, messages []map[string]any) string {
	return NewHistoryHasher(messages, nil, nil).HashPrefixNoTools(accountID, modelID, len(messages))
}

// HashWithAppended returns the SHA-256 hex digest for messages + extra on
// (accountID, modelID) in O(len(extra)), reusing the pre-normalized history prefix.
func (h *HistoryHasher) HashWithAppended(accountID, modelID string, extra ...map[string]any) string {
	if h == nil {
		return ""
	}
	ab, _ := json.Marshal(accountID)
	mb, _ := json.Marshal(modelID)
	hasher := sha256.New()
	hasher.Write([]byte{'['})
	hasher.Write(ab)
	hasher.Write([]byte{','})
	hasher.Write(mb)
	hasher.Write([]byte{',', '['})
	hasher.Write(h.joinedMsgs)
	wroteAny := len(h.joinedMsgs) > 0
	for _, m := range extra {
		if wroteAny {
			hasher.Write([]byte{','})
		}
		entryBytes, _ := json.Marshal(normalizeMessageForHash(m))
		hasher.Write(entryBytes)
		wroteAny = true
	}
	hasher.Write(h.footer)
	var sum [sha256.Size]byte
	return hex.EncodeToString(hasher.Sum(sum[:0]))
}

// HashHistoryWithTools computes a deterministic SHA-256 hash over (accountID, modelID, messages, tools, toolChoice)
// so changes to images, tool_call_id, assistant text, or tool definitions never collide in SessionCache.
func HashHistoryWithTools(accountID, modelID string, messages []map[string]any, tools any, toolChoice any) string {
	return NewHistoryHasher(messages, tools, toolChoice).HashPrefix(accountID, modelID, len(messages))
}

func normalizeMessageForHash(m map[string]any) any {
	if m == nil {
		return nil
	}
	role, _ := m["role"].(string)
	if role == "developer" {
		role = "system"
	}
	var text string
	var imgDigests []string
	if s, ok := m["content"].(string); ok {
		text = s
	} else if arr, ok := m["content"].([]any); ok {
		var parts []string
		for _, pAny := range arr {
			p, _ := pAny.(map[string]any)
			if p == nil {
				continue
			}
			pType, _ := p["type"].(string)
			if pType == "text" || pType == "input_text" {
				t, _ := p["text"].(string)
				parts = append(parts, t)
			} else if att := extractSingleImagePart(p, len(imgDigests)); att != nil {
				if att.RemoteURL != "" {
					imgDigests = append(imgDigests, "url:"+att.RemoteURL)
				} else if len(att.Data) > 0 {
					sum := sha256.Sum256(att.Data)
					imgDigests = append(imgDigests, "sha256:"+hex.EncodeToString(sum[:]))
				}
			}
		}
		text = strings.Join(parts, "\n")
	}

	// System and developer messages carry instructions that agent harnesses
	// frequently refresh per turn (clock, cwd, memory counts, step counters).
	// Key on the role with a fixed placeholder so volatile system text does not
	// break SessionCache continuation while preserving the message split index.
	if role == "system" {
		text = "\x00system\x00"
	} else if role == "user" || role == "custom" {
		trimmedText := strings.TrimSpace(text)
		if strings.HasPrefix(trimmedText, "[PI PLAN CURRENT MODE]") {
			text = "[PI PLAN CURRENT MODE]"
		} else if strings.HasPrefix(trimmedText, "[PI TEAM CURRENT MODE]") {
			text = "[PI TEAM CURRENT MODE]"
		}
	}

	var normTools []map[string]any
	if tcs, ok := m["tool_calls"].([]any); ok && len(tcs) > 0 {
		for _, tcAny := range tcs {
			tc, _ := tcAny.(map[string]any)
			if tc == nil {
				continue
			}
			tcID, _ := tc["id"].(string)
			fn := tc
			if sub, ok := tc["function"].(map[string]any); ok {
				fn = sub
			}
			name, _ := fn["name"].(string)
			var args any = map[string]any{}
			if s, ok := fn["arguments"].(string); ok {
				var parsed any
				if err := json.Unmarshal([]byte(s), &parsed); err == nil && parsed != nil {
					args = parsed
				}
			} else if fn["arguments"] != nil {
				args = fn["arguments"]
			}
			normTools = append(normTools, map[string]any{"id": tcID, "name": name, "args": args})
		}
	}

	entry := map[string]any{
		"role": role,
		"text": text,
	}
	if role == "tool" || role == "function" {
		if tcID, _ := m["tool_call_id"].(string); tcID != "" {
			entry["tool_call_id"] = tcID
		}
		if name, _ := m["name"].(string); name != "" {
			entry["name"] = name
		}
	}
	if len(normTools) > 0 {
		entry["tools"] = normTools
	}
	if len(imgDigests) > 0 {
		entry["images"] = imgDigests
	}
	return entry
}

func contentToText(content any, imageCounter *int) string {
	switch c := content.(type) {
	case nil:
		return ""
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			if s, ok := item.(string); ok {
				if s != "" {
					parts = append(parts, s)
				}
			} else if m, ok := item.(map[string]any); ok && m != nil {
				if t, ok := m["text"].(string); ok && t != "" {
					parts = append(parts, t)
				} else if att := extractSingleImagePartWithMode(m, *imageCounter, true); att != nil {
					*imageCounter++
					if strings.HasPrefix(att.ContentType, "image/") {
						parts = append(parts, fmt.Sprintf("[Attached image #%d]", *imageCounter))
					} else {
						parts = append(parts, fmt.Sprintf("[Attached file #%d: %s (%s)]", *imageCounter, att.Filename, att.ContentType))
					}
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		b, _ := json.Marshal(c)
		return string(b)
	}
}

func extractReasoning(m map[string]any) string {
	if s, ok := m["reasoning_content"].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if s, ok := m["thinking"].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if arr, ok := m["content"].([]any); ok {
		var parts []string
		for _, item := range arr {
			if sub, ok := item.(map[string]any); ok && sub["type"] == "thinking" {
				if t, ok := sub["thinking"].(string); ok && strings.TrimSpace(t) != "" {
					parts = append(parts, strings.TrimSpace(t))
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}
