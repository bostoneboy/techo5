package media

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestICYReaderStripsMetadataAndParsesStreamTitle(t *testing.T) {
	// Build a synthetic stream with metaint=8:
	// [8 audio bytes][meta1][8 audio bytes][empty meta][8 audio bytes][meta2]
	makeBlock := func(s string) []byte {
		if s == "" {
			return []byte{0}
		}
		pad := (len(s) + 15) / 16 * 16
		b := make([]byte, 1+pad)
		b[0] = byte(pad / 16)
		copy(b[1:], s)
		return b
	}

	var wire bytes.Buffer
	wire.WriteString("AAAAAAAA")
	wire.Write(makeBlock("StreamTitle='蔡依林 - 親愛的對象';StreamUrl='';"))
	wire.WriteString("BBBBBBBB")
	wire.Write(makeBlock(""))
	wire.WriteString("CCCCCCCC")
	wire.Write(makeBlock("StreamTitle='Journey - Don't Stop Believin'';"))
	wire.WriteString("DDDD")

	type meta struct{ title, artist string }
	var got []meta
	ir := newICYReader(&wire, 8, func(title, artist string) {
		got = append(got, meta{title, artist})
	})

	audio, err := io.ReadAll(ir)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(audio) != "AAAAAAAABBBBBBBBCCCCCCCCDDDD" {
		t.Fatalf("audio = %q, want clean audio without metadata bytes", string(audio))
	}
	want := []meta{
		{title: "親愛的對象", artist: "蔡依林"},
		{title: "Don't Stop Believin'", artist: "Journey"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("metadata = %+v, want %+v", got, want)
	}
}

func TestParseStreamTitle(t *testing.T) {
	for _, c := range []struct {
		in     string
		title  string
		artist string
	}{
		{"蔡依林 - 親愛的對象", "親愛的對象", "蔡依林"},
		{"CRI 环球资讯广播", "CRI 环球资讯广播", ""},
		{"-", "", ""},
		{"", "", ""},
		{`text="Static" song_spot="M" MediaBaseId="1"`, "Static", ""},
		{`adContext="abc"`, "", ""},
	} {
		gotTitle, gotArtist := parseStreamTitle(c.in)
		if gotTitle != c.title || gotArtist != c.artist {
			t.Errorf("parseStreamTitle(%q) = (%q, %q), want (%q, %q)", c.in, gotTitle, gotArtist, c.title, c.artist)
		}
	}
}

func TestFFmpegArgsSafety(t *testing.T) {
	pipeArgs := ffmpegPipeArgs("")
	if !slices.Contains(pipeArgs, "pipe") || slices.Contains(pipeArgs, "file") {
		t.Errorf("unexpected pipeArgs: %v", pipeArgs)
	}
	aacArgs := ffmpegPipeArgs("audio/aacp; charset=utf-8")
	if idx := slices.Index(aacArgs, "-f"); idx < 0 || idx+1 >= len(aacArgs) || aacArgs[idx+1] != "aac" {
		t.Errorf("expected -f aac before -i for audio/aacp: %v", aacArgs)
	}
	urlArgs := ffmpegURLArgs("https://sk.cri.cn/905.m3u8")
	if !slices.Contains(urlArgs, "http,https,tcp,tls,hls,crypto") {
		t.Errorf("unexpected protocol whitelist in urlArgs: %v", urlArgs)
	}
	if slices.Contains(urlArgs, "-ca_file") {
		t.Errorf("urlArgs should not pass -ca_file (breaks https->http redirects): %v", urlArgs)
	}
	if !isHLSURL("https://sk.cri.cn/905.m3u8?token=abc") {
		t.Error("isHLSURL missed .m3u8 with query string")
	}
	if !isHLSContentType("application/vnd.apple.mpegurl; charset=utf-8") {
		t.Error("isHLSContentType missed vnd.apple.mpegurl")
	}
}

func TestFFmpegPipeAndURLSubprocess(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "fake-ffmpeg.sh")
	script := `#!/bin/sh
if [ "$*" != "${*%pipe:0*}" ]; then
  cat
else
  echo "  Metadata:" >&2
  echo "    StreamTitle     : Eagles - Take It Easy" >&2
  printf '12345678'
fi
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	origBin, origPriv := ffmpegBinOverride, ffmpegNoDropPriv
	ffmpegBinOverride, ffmpegNoDropPriv = fake, true
	t.Cleanup(func() { ffmpegBinOverride, ffmpegNoDropPriv = origBin, origPriv })

	// 1. Pipe mode passes bytes through stdin -> stdout.
	fs, err := openFFmpegPipe(context.Background(), strings.NewReader("PCM_BYTES"), "audio/aacp")
	if err != nil {
		t.Fatalf("openFFmpegPipe: %v", err)
	}
	out, err := io.ReadAll(fs)
	_ = fs.Close()
	if err != nil {
		t.Fatalf("pipe ReadAll: %v", err)
	}
	if string(out) != "PCM_BYTES" {
		t.Fatalf("pipe out = %q, want PCM_BYTES", string(out))
	}

	// 2. URL mode emits PCM on stdout and parses StreamTitle from stderr.
	gotCh := make(chan [2]string, 1)
	fs2, err := openFFmpegURL(context.Background(), "https://example.com/live.m3u8", func(title, artist string) {
		gotCh <- [2]string{title, artist}
	})
	if err != nil {
		t.Fatalf("openFFmpegURL: %v", err)
	}
	out2, err := io.ReadAll(fs2)
	_ = fs2.Close()
	if err != nil {
		t.Fatalf("url ReadAll: %v", err)
	}
	if string(out2) != "12345678" {
		t.Fatalf("url out = %q, want 12345678", string(out2))
	}
	select {
	case meta := <-gotCh:
		if meta != [2]string{"Take It Easy", "Eagles"} {
			t.Fatalf("stderr StreamTitle = %v, want [Take It Easy Eagles]", meta)
		}
	case <-time.After(time.Second):
		t.Fatal("did not receive StreamTitle parsed from ffmpeg stderr")
	}
}
