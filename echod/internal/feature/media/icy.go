package media

import (
	"bytes"
	"io"
	"regexp"
	"strings"
)

// icyReader strips inline SHOUTcast/Icecast metadata blocks interleaved every metaint audio bytes
// when a stream is requested with "Icy-MetaData: 1". Downstream decoders (go-mp3 or techo5-ffmpeg)
// receive clean audio bytes while onTitle is called whenever StreamTitle changes.
type icyReader struct {
	r         io.Reader
	metaint   int
	remaining int
	lastRaw   string
	hasLast   bool
	onTitle   func(title, artist string)
}

func newICYReader(r io.Reader, metaint int, onTitle func(title, artist string)) *icyReader {
	return &icyReader{
		r:         r,
		metaint:   metaint,
		remaining: metaint,
		onTitle:   onTitle,
	}
}

func (ir *icyReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if ir.remaining == 0 {
		if err := ir.readMeta(); err != nil {
			return 0, err
		}
		ir.remaining = ir.metaint
	}
	if len(p) > ir.remaining {
		p = p[:ir.remaining]
	}
	n, err := ir.r.Read(p)
	ir.remaining -= n
	return n, err
}

func (ir *icyReader) readMeta() error {
	var lb [1]byte
	if _, err := io.ReadFull(ir.r, lb[:]); err != nil {
		return err
	}
	metaLen := int(lb[0]) * 16
	if metaLen == 0 {
		return nil
	}
	buf := make([]byte, metaLen)
	if _, err := io.ReadFull(ir.r, buf); err != nil {
		return err
	}
	buf = bytes.TrimRight(buf, "\x00")
	raw, ok := extractStreamTitle(string(buf))
	if !ok {
		return nil
	}
	if ir.hasLast && raw == ir.lastRaw {
		return nil
	}
	ir.lastRaw = raw
	ir.hasLast = true
	if ir.onTitle != nil {
		title, artist := parseStreamTitle(raw)
		ir.onTitle(title, artist)
	}
	return nil
}

// extractStreamTitle pulls the value from a SHOUTcast metadata payload such as:
//
//	StreamTitle='Artist - Song';StreamUrl='';
//
// It looks for the terminating "';" (or trailing "'") so apostrophes inside song titles
// (e.g. "Don't Stop Believin'") are preserved.
func extractStreamTitle(block string) (string, bool) {
	const prefix = "StreamTitle='"
	idx := strings.Index(block, prefix)
	if idx < 0 {
		return "", false
	}
	rest := block[idx+len(prefix):]
	if end := strings.Index(rest, "';"); end >= 0 {
		return strings.TrimSpace(rest[:end]), true
	}
	if end := strings.LastIndex(rest, "'"); end >= 0 {
		return strings.TrimSpace(rest[:end]), true
	}
	return strings.TrimSpace(rest), true
}

var icyTagTextRe = regexp.MustCompile(`\btext="([^"]*)"`)

// parseStreamTitle splits an ICY StreamTitle into (title, artist) for the Now Playing screen.
// Standard radio streams send "Artist - Song Title"; if there is no " - " separator, the whole
// text is treated as the title with an empty artist.
func parseStreamTitle(raw string) (title, artist string) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "-" {
		return "", ""
	}
	// Strip iHeart / StreamTheWorld ad-tag payloads (e.g. text="Static" song_spot="M" ...).
	if strings.Contains(raw, "song_spot=") || strings.Contains(raw, "adContext=") {
		if m := icyTagTextRe.FindStringSubmatch(raw); len(m) == 2 {
			raw = strings.TrimSpace(m[1])
		} else {
			return "", ""
		}
		if raw == "" {
			return "", ""
		}
	}
	if left, right, ok := strings.Cut(raw, " - "); ok {
		left = strings.TrimSpace(left)
		right = strings.TrimSpace(right)
		if left != "" && right != "" {
			return right, left
		}
		if right != "" {
			return right, ""
		}
		return left, ""
	}
	return raw, ""
}
