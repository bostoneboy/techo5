package media

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/speaker"
)

const (
	ffmpeg32Path  = "/usr/local/bin/techo5-ffmpeg"
	ffmpeg64Path  = "/usr/local/bin/techo5-ffmpeg64"
	ffmpegCAFile  = "/etc/ssl/certs/ca-certificates.crt"
	ffmpegAidInet = 3003
)

var (
	// ffmpegBinOverride lets tests inject a fake decoder binary without touching the host.
	ffmpegBinOverride string
	// ffmpegNoDropPriv lets tests run without root/techo5-video credentials.
	ffmpegNoDropPriv bool
	// ffmpegCredFn looks up the unprivileged user for the decoder subprocess.
	ffmpegCredFn = lookupFFmpegCred
)

var detectedFFmpeg = sync.OnceValue(func() string {
	if p := os.Getenv("TECHO5_FFMPEG"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	var u unix.Utsname
	machine := ""
	if unix.Uname(&u) == nil {
		machine = unix.ByteSliceToString(u.Machine[:])
	}
	if machine == "aarch64" {
		if _, err := os.Stat(ffmpeg64Path); err == nil {
			return ffmpeg64Path
		}
	}
	if _, err := os.Stat(ffmpeg32Path); err == nil {
		return ffmpeg32Path
	}
	return ""
})

func ffmpegPath() string {
	if ffmpegBinOverride != "" {
		return ffmpegBinOverride
	}
	return detectedFFmpeg()
}

func hasFFmpeg() bool {
	return ffmpegPath() != ""
}

func isHLSURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	p := strings.ToLower(u.Path)
	return strings.HasSuffix(p, ".m3u8") || strings.HasSuffix(p, ".m3u")
}

func isHLSContentType(contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	return ct == "application/vnd.apple.mpegurl" || ct == "application/x-mpegurl" || ct == "audio/mpegurl"
}

func lookupFFmpegCred() (*syscall.Credential, error) {
	if os.Geteuid() != 0 {
		// Non-root environment (e.g. unit tests / desktop): run as current user.
		return nil, nil
	}
	for _, name := range []string{"techo5-video", "nobody"} {
		u, err := user.Lookup(name)
		if err != nil {
			continue
		}
		uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
		gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
		if err1 != nil || err2 != nil || uid == 0 || gid == 0 {
			continue
		}
		c := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: []uint32{ffmpegAidInet}}
		if g, err := user.LookupGroup("inet"); err == nil {
			if id, err := strconv.ParseUint(g.Gid, 10, 32); err == nil {
				c.Groups = []uint32{uint32(id)}
			}
		}
		return c, nil
	}
	return nil, errors.New("no unprivileged user found for ffmpeg decoder")
}

func ffmpegEnv() []string {
	env := []string{"PATH=/usr/bin:/bin", "HOME=/"}
	if _, err := os.Stat(ffmpegCAFile); err == nil {
		// Using SSL_CERT_FILE instead of -ca_file ensures OpenSSL verifies HTTPS streams
		// while never failing on https:// -> http:// 302 redirects (e.g. Revma).
		env = append(env, "SSL_CERT_FILE="+ffmpegCAFile)
	}
	return env
}

// ffmpegInputFormat maps common streaming Content-Types to an explicit FFmpeg demuxer name so
// pipe mode skips container format probing and starts emitting PCM immediately.
func ffmpegInputFormat(contentType string) string {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch ct {
	case "audio/aac", "audio/aacp", "audio/x-aac", "audio/aac-adts":
		return "aac"
	case "audio/ogg", "application/ogg":
		return "ogg"
	}
	return ""
}

// ffmpegPipeArgs builds ffmpeg arguments to decode an arbitrary audio stream (AAC/AAC+/Ogg/Opus)
// fed over stdin (pipe:0) with zero network access.
func ffmpegPipeArgs(contentType string) []string {
	args := []string{
		"-hide_banner", "-nostdin", "-loglevel", "error",
		"-protocol_whitelist", "pipe",
		"-fflags", "+nobuffer",
		"-analyzeduration", "300000",
		"-probesize", "16384",
	}
	if fmtName := ffmpegInputFormat(contentType); fmtName != "" {
		args = append(args, "-f", fmtName)
	}
	return append(args,
		"-i", "pipe:0",
		"-vn", "-sn", "-dn",
		"-f", "s16le", "-acodec", "pcm_s16le",
		"-ac", strconv.Itoa(speaker.Channels),
		"-ar", strconv.Itoa(speaker.Rate),
		"pipe:1",
	)
}

// ffmpegURLArgs builds ffmpeg arguments to fetch and decode an HLS (.m3u8) stream directly over
// HTTP/HTTPS, outputting 48 kHz stereo S16_LE PCM to stdout (pipe:1).
func ffmpegURLArgs(streamURL string) []string {
	return []string{
		"-hide_banner", "-nostdin", "-nostats", "-loglevel", "info",
		"-protocol_whitelist", "http,https,tcp,tls,hls,crypto",
		"-fflags", "+nobuffer",
		"-analyzeduration", "500000",
		"-probesize", "65536",
		"-rw_timeout", "15000000",
		"-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "4",
		"-i", streamURL,
		"-vn", "-sn", "-dn",
		"-f", "s16le", "-acodec", "pcm_s16le",
		"-ac", strconv.Itoa(speaker.Channels),
		"-ar", strconv.Itoa(speaker.Rate),
		"pipe:1",
	}
}

// wrapFFmpeg applies resource limits and lower scheduling priority before execing ffmpeg, matching
// feature/video/proc.go. Only used when running on Linux with /bin/sh available.
func wrapFFmpeg(bin string, args []string) (string, []string) {
	if ffmpegNoDropPriv || os.Geteuid() != 0 {
		return bin, args
	}
	script := "echo 1000 > /proc/self/oom_score_adj 2>/dev/null; " +
		"ulimit -v 655360 -f 0 -c 0 -n 64 && " +
		`exec nice -n 5 "$0" "$@"`
	return "/bin/sh", append([]string{"-c", script, bin}, args...)
}

type ffmpegSamples struct {
	cmd      *exec.Cmd
	cancel   context.CancelFunc
	stdout   io.ReadCloser
	done     chan struct{}
	waitErr  error
	errLines []string
	errMu    sync.Mutex
	once     sync.Once
}

// openFFmpegPipe decodes audio bytes from in through techo5-ffmpeg into 48 kHz stereo S16_LE PCM.
func openFFmpegPipe(ctx context.Context, in io.Reader, contentType string) (*ffmpegSamples, error) {
	return startFFmpeg(ctx, ffmpegPipeArgs(contentType), in, nil)
}

// openFFmpegURL fetches and decodes an HLS (or direct) stream URL through techo5-ffmpeg into
// 48 kHz stereo S16_LE PCM, reporting any StreamTitle metadata seen on stderr via onTitle.
func openFFmpegURL(ctx context.Context, streamURL string, onTitle func(title, artist string)) (*ffmpegSamples, error) {
	return startFFmpeg(ctx, ffmpegURLArgs(streamURL), nil, onTitle)
}

func startFFmpeg(parent context.Context, args []string, in io.Reader, onTitle func(title, artist string)) (*ffmpegSamples, error) {
	bin := ffmpegPath()
	if bin == "" {
		return nil, errors.New("ffmpeg decoder is not installed")
	}
	var cred *syscall.Credential
	if !ffmpegNoDropPriv {
		var err error
		cred, err = ffmpegCredFn()
		if err != nil {
			return nil, err
		}
	}

	ctx, cancel := context.WithCancel(parent)
	name, argv := wrapFFmpeg(bin, args)
	cmd := exec.CommandContext(ctx, name, argv...)
	cmd.Dir = "/"
	cmd.Env = ffmpegEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: cred,
		Setpgid:    true,
		Pdeathsig:  syscall.SIGKILL,
	}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second

	outR, outW, err := os.Pipe()
	if err != nil {
		cancel()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		cancel()
		return nil, err
	}
	cmd.Stdout = outW
	cmd.Stderr = errW

	var stdin io.WriteCloser
	if in != nil {
		stdin, err = cmd.StdinPipe()
		if err != nil {
			_ = outR.Close()
			_ = outW.Close()
			_ = errR.Close()
			_ = errW.Close()
			cancel()
			return nil, err
		}
	}

	if err := cmd.Start(); err != nil {
		_ = outR.Close()
		_ = outW.Close()
		_ = errR.Close()
		_ = errW.Close()
		cancel()
		return nil, fmt.Errorf("starting ffmpeg: %w", err)
	}
	// Parent closes write ends so EOF is delivered only when the child exits.
	_ = outW.Close()
	_ = errW.Close()

	fs := &ffmpegSamples{
		cmd:    cmd,
		cancel: cancel,
		stdout: outR,
		done:   make(chan struct{}),
	}

	if stdin != nil {
		go func() {
			_, _ = io.Copy(stdin, in)
			_ = stdin.Close()
		}()
	}

	var stderrDone sync.WaitGroup
	stderrDone.Add(1)
	go func() {
		defer stderrDone.Done()
		defer errR.Close()
		sc := bufio.NewScanner(errR)
		sc.Buffer(make([]byte, 4096), 64*1024)
		lastTitle := ""
		for sc.Scan() {
			line := sc.Text()
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if onTitle != nil {
				if k, v, ok := strings.Cut(trimmed, ":"); ok && strings.TrimSpace(k) == "StreamTitle" {
					raw := strings.TrimSpace(v)
					if raw != lastTitle {
						lastTitle = raw
						title, artist := parseStreamTitle(raw)
						onTitle(title, artist)
					}
				}
			}
			fs.errMu.Lock()
			if len(fs.errLines) >= 8 {
				fs.errLines = fs.errLines[1:]
			}
			fs.errLines = append(fs.errLines, trimmed)
			fs.errMu.Unlock()
		}
	}()

	go func() {
		stderrDone.Wait()
		fs.waitErr = cmd.Wait()
		close(fs.done)
	}()

	slog.Info("media: decoding stream with ffmpeg", "mode", map[bool]string{true: "pipe", false: "url"}[in != nil])
	return fs, nil
}

func (f *ffmpegSamples) Read(p []byte) (int, error) {
	n, err := f.stdout.Read(p)
	if n > 0 || err == nil {
		return n, err
	}
	if errors.Is(err, io.EOF) {
		<-f.done
		if f.waitErr != nil {
			f.errMu.Lock()
			tail := strings.Join(f.errLines, "; ")
			f.errMu.Unlock()
			if tail != "" {
				return 0, fmt.Errorf("ffmpeg: %w (%s)", f.waitErr, tail)
			}
			return 0, fmt.Errorf("ffmpeg: %w", f.waitErr)
		}
	}
	return 0, err
}

func (f *ffmpegSamples) Close() error {
	f.once.Do(func() {
		f.cancel()
		_ = f.stdout.Close()
		<-f.done
	})
	return nil
}
