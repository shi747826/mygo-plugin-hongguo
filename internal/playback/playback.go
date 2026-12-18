// Package playback prepares complete MP4 files for native video playback.
package playback

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
	"github.com/shi747826/mygo-plugin-hongguo/internal/bvc2"
	"github.com/shi747826/mygo-plugin-hongguo/internal/cenc"
)

const (
	maxConcurrent        = 2
	maxFileBytes   int64 = 2 << 30
	prepareTimeout       = 15 * time.Minute
	networkTimeout       = 30 * time.Second
)

var ErrClosed = errors.New("playback manager is closed")

// DisableFFmpeg selects direct playback only, without resolving or launching an executable.
// Mobile callers use this even when an FFmpeg executable exists on the device.
const DisableFFmpeg = "mobile:no-ffmpeg"

var ErrUnsupported = errors.New("this stream requires FFmpeg; protected or separate audio streams are unsupported in mobile playback")

// Manager owns a loopback HTTP server and all of its prepared files.
// Close cancels active preparations and releases all sessions.
type Manager struct {
	mu         sync.Mutex
	closed     bool
	closeDone  chan struct{}
	closeErr   error
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	slots      chan struct{}
	sessions   map[string]*Session
	server     *http.Server
	origin     string
	ffmpeg     string
	directOnly bool
	// Limits are private so tests can exercise failure paths cheaply.
	maxBytes int64
	timeout  time.Duration
}

// Session describes the selected representation. Close is safe to call repeatedly.
// Codec is preserved: remuxing does not make HEVC decodable on unsupported systems.
type Session struct {
	URL        string
	Definition string
	Codec      string
	manager    *Manager
	token      string
	mu         sync.Mutex
	closed     bool
	file       string
	dir        string
	lastAccess atomic.Int64
}

// LastAccess reports the most recent time this session was created or served.
func (s *Session) LastAccess() time.Time {
	if s == nil {
		return time.Time{}
	}
	ns := s.lastAccess.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func (s *Session) touch() {
	if s != nil {
		s.lastAccess.Store(time.Now().UnixNano())
	}
}

// New starts an HTTP server on an ephemeral IPv4 loopback port. ffmpeg is
// resolved from the argument, MYGO_PLAYER_FFMPEG, then PATH; it is never downloaded.
// Direct playback remains available when ffmpeg is not installed.
func New(ffmpegPath string) (*Manager, error) {
	directOnly := ffmpegPath == DisableFFmpeg
	if directOnly {
		ffmpegPath = ""
	}
	if !directOnly && ffmpegPath == "" {
		ffmpegPath = os.Getenv("MYGO_PLAYER_FFMPEG")
	}
	if !directOnly && ffmpegPath == "" {
		ffmpegPath, _ = exec.LookPath("ffmpeg")
	} else if !directOnly {
		resolved, err := exec.LookPath(ffmpegPath)
		if err != nil {
			return nil, errors.New("configured ffmpeg executable is unavailable")
		}
		ffmpegPath = resolved
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("start playback server: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{ctx: ctx, cancel: cancel, closeDone: make(chan struct{}), slots: make(chan struct{}, maxConcurrent), sessions: make(map[string]*Session), origin: "http://" + ln.Addr().String(), ffmpeg: ffmpegPath, directOnly: directOnly, maxBytes: maxFileBytes, timeout: prepareTimeout}
	m.server = &http.Server{Handler: withAppCORS(http.HandlerFunc(m.serve)), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	go func() { _ = m.server.Serve(ln) }()
	go cleanOrphanTempDirs()
	return m, nil
}

func cleanOrphanTempDirs() {
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-2 * time.Hour)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "hongguo-playback-") && !strings.HasPrefix(name, "hongguo-mobile-") {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(os.TempDir(), name))
	}
}

func validURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

// Prepare selects quality and either returns a validated original URL or prepares
// a complete seekable MP4. Errors deliberately omit media addresses and secrets.
func (m *Manager) Prepare(ctx context.Context, pb *model.Playback, quality string) (*Session, error) {
	return m.PrepareWithOptions(ctx, pb, quality, false)
}

// PrepareWithOptions behaves like Prepare. When prefetch is true, direct streams
// are downloaded to a local temporary file for offline playback and software
// transcoding threads are capped so background preloading does not starve playback.
func (m *Manager) PrepareWithOptions(ctx context.Context, pb *model.Playback, quality string, prefetch bool) (*Session, error) {
	if ctx == nil {
		return nil, errors.New("playback context is missing")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrClosed
	}
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := pb.Select(quality)
	if err != nil {
		return nil, errors.New("requested playback quality is unavailable")
	}
	if !validURL(stream.URL) || (pb.AudioURL != "" && !validURL(pb.AudioURL)) {
		return nil, errors.New("media URL must use HTTP or HTTPS without credentials")
	}
	s := &Session{Definition: stream.Definition, Codec: stream.Codec, manager: m}
	s.touch()
	vvc := isBVC2(stream.Codec)
	if vvc && m.directOnly {
		return nil, ErrUnsupported
	}
	// A direct CDN URL skips FFmpeg, but Windows cannot decode HEVC in WebView2,
	// so those streams must still go through the transcoding path below.
	// Foreground playback returns the remote URL for instant start; background
	// prefetch downloads the MP4 locally so playback continues offline.
	if !pb.Protected && !stream.Protected && pb.AudioURL == "" && !vvc && !(runtime.GOOS == "windows" && isHEVC(stream.Codec)) {
		if !prefetch {
			s.URL = stream.URL
			return m.register(ctx, s)
		}
		return m.prepareDirectPrefetch(ctx, s, stream.URL)
	}
	if m.directOnly {
		// Mobile hosts cannot run FFmpeg. A single CENC encrypted stream is
		// decrypted in Go and served from the loopback server; anything else
		// (a separate audio track, subsample encryption) stays unsupported.
		if pb.AudioURL != "" {
			return nil, ErrUnsupported
		}
		if !pb.Protected && !stream.Protected {
			s.URL = stream.URL
			return m.register(ctx, s)
		}
		key, err := contentKey(pb)
		if err != nil {
			// Without a derivable key there is nothing a mobile host can play.
			return nil, ErrUnsupported
		}
		dir, err := os.MkdirTemp("", "hongguo-mobile-")
		if err != nil {
			return nil, errors.New("unable to create playback temporary directory")
		}
		s.dir, s.file = dir, filepath.Join(dir, "video.mp4")
		success := false
		defer func() {
			if !success {
				_ = s.Close()
			}
		}()
		data, err := download(ctx, stream.URL, m.maxBytes)
		if err != nil {
			return nil, err
		}
		plain, err := cenc.Decrypt(data, key)
		if err != nil {
			if errors.Is(err, cenc.ErrUnsupported) {
				return nil, ErrUnsupported
			}
			return nil, errors.New("unable to decrypt this stream")
		}
		if err := os.WriteFile(s.file, plain, 0o600); err != nil {
			return nil, errors.New("unable to store the decrypted stream")
		}
		success = true
		return m.register(ctx, s)
	}
	if m.ffmpeg == "" {
		return nil, errors.New("ffmpeg is required to prepare this stream; set MYGO_PLAYER_FFMPEG or install ffmpeg")
	}
	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var key string
	if pb.Protected || stream.Protected {
		// ContentKey requires the model-level flag even when only the stream is marked.
		copyPB := *pb
		copyPB.Protected = true
		k, err := sdk.ContentKey(&copyPB)
		if err != nil {
			return nil, errors.New("unable to derive playback content key")
		}
		key = k.Hex
	}
	dir, err := os.MkdirTemp("", "hongguo-playback-")
	if err != nil {
		return nil, errors.New("unable to create playback temporary directory")
	}
	s.dir, s.file = dir, filepath.Join(dir, "video.mp4")
	success := false
	defer func() {
		if !success {
			_ = s.Close()
		}
	}()
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	input := func(raw string) {
		args = append(args, "-rw_timeout", fmt.Sprint(networkTimeout.Microseconds()), "-protocol_whitelist", "http,https,httpproxy,tcp,tls,crypto")
		if key != "" {
			args = append(args, "-decryption_key", key)
		}
		args = append(args, "-i", raw)
	}
	if vvc {
		// The private bv2C configuration must be rebuilt before FFmpeg can
		// recognise the standard VVC bitstream. Browsers need H.264 output.
		data, err := download(ctx, stream.URL, min(m.maxBytes, 256<<20))
		if err != nil {
			return nil, err
		}
		if key != "" {
			keyBytes, err := hex.DecodeString(key)
			if err != nil {
				return nil, errors.New("unable to derive playback content key")
			}
			data, err = cenc.Decrypt(data, keyBytes)
			if err != nil {
				return nil, errors.New("unable to decrypt this stream")
			}
		}
		data, err = bvc2.Normalize(data)
		if err != nil {
			return nil, errors.New("unable to normalize ByteVC2 media")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		inputFile := filepath.Join(dir, "input-vvc.mp4")
		if err := os.WriteFile(inputFile, data, 0o600); err != nil {
			return nil, errors.New("unable to store the VVC stream")
		}
		defer os.Remove(inputFile)
		args = append(args, "-i", inputFile)
	} else {
		input(stream.URL)
	}
	if pb.AudioURL != "" {
		input(pb.AudioURL)
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
	} else {
		args = append(args, "-map", "0:v:0?", "-map", "0:a:0?")
	}
	hevc := isHEVC(stream.Codec)
	// AVFoundation expects the hvc1 sample entry for HEVC in MP4. The service
	// uses bytevc1 for HEVC; preserve Codec metadata for native capability errors.
	if vvc || (hevc && runtime.GOOS == "windows") {
		// Neither WebView engine decodes VVC, and WebView2 needs a separately
		// installed HEVC codec. H.264 keeps automatic playback working.
		args = append(args, "-c:a", "copy", "-c:v", "libx264", "-preset", "superfast", "-crf", "22", "-tag:v", "avc1")
		if prefetch {
			threads := max(2, min(4, runtime.NumCPU()/2))
			args = append(args, "-threads", fmt.Sprint(threads))
		}
	} else {
		args = append(args, "-c", "copy")
		if hevc {
			args = append(args, "-tag:v", "hvc1")
		}
	}
	args = append(args, "-movflags", "+faststart", "-fs", fmt.Sprint(m.maxBytes), s.file)
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	cmd := exec.CommandContext(runCtx, m.ffmpeg, args...)
	configureFFmpegCommand(cmd)
	// Keep a bounded private diagnostic buffer. Only fixed classifications,
	// never stderr text or substrings, may cross the Prepare error boundary.
	stderr := &diagnosticBuffer{}
	cmd.Stderr = stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return nil, errors.New("unable to start ffmpeg")
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	tooLarge := false
	var runErr error
waitLoop:
	for {
		select {
		case runErr = <-done:
			break waitLoop
		case <-ticker.C:
			if info, err := os.Stat(s.file); err == nil && info.Size() >= m.maxBytes {
				tooLarge = true
				runCancel()
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, statErr := os.Stat(s.file)
	if tooLarge || (statErr == nil && info.Size() >= m.maxBytes) {
		return nil, errors.New("prepared media exceeds disk size limit")
	}
	if runErr != nil {
		return nil, errors.New("ffmpeg could not remux media: " + classifyDiagnostic(stderr.data))
	}
	if statErr != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, errors.New("ffmpeg produced no playable media")
	}
	registered, err := m.register(ctx, s)
	if err != nil {
		return nil, err
	}
	success = true
	return registered, nil
}

// isBVC2 reports whether a stream uses ByteVC2 (the service calls it bytevc2).
// FFmpeg cannot read its private sample entry until bvc2.Normalize rewrites it.
func isBVC2(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "bytevc2", "bvc2", "h266", "vvc":
		return true
	}
	return false
}

// isHEVC reports whether a stream uses the HEVC family (the service calls it bytevc1).
func isHEVC(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "bytevc1", "hevc", "h265", "h.265", "hvc1", "hev1":
		return true
	}
	return false
}

const diagnosticLimit = 32 << 10

// diagnosticBuffer continues draining the process after reaching its memory
// limit. Returning the original length avoids breaking ffmpeg's stderr pipe.
// It has one writer (os/exec's copy goroutine), and is read only after Wait.
type diagnosticBuffer struct{ data []byte }

func (b *diagnosticBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := diagnosticLimit - len(b.data); remaining > 0 {
		b.data = append(b.data, p[:min(len(p), remaining)]...)
	}
	return n, nil
}

var httpDiagnosticStatus = regexp.MustCompile(`(?:http error |server returned |http/[0-9.]+ )([45][0-9]{2})\b`)

// classifyDiagnostic returns an allowlisted label, never a redacted version of
// raw text. This also protects secrets split across lines or truncated at limit.
func classifyDiagnostic(raw []byte) string {
	text := strings.ToLower(string(raw))
	contains := func(patterns ...string) bool {
		for _, pattern := range patterns {
			if strings.Contains(text, pattern) {
				return true
			}
		}
		return false
	}
	switch {
	case contains("not on whitelist", "protocol_whitelist", "protocol not found", "protocol is not supported"):
		return "protocol whitelist rejected an input protocol"
	case httpDiagnosticStatus.MatchString(text):
		// The regular expression permits only a three-digit 4xx/5xx status.
		return "HTTP status " + httpDiagnosticStatus.FindStringSubmatch(text)[1]
	case contains("decrypt", "encryption key", "invalid encryption", "cenc"):
		return "decryption failed or encryption format is unsupported"
	case contains("codec", "muxer", "could not find tag", "could not write header", "not currently supported in container"):
		return "codec or MP4 mux compatibility failure"
	default:
		return "media preparation failed (unclassified)"
	}
}

func (m *Manager) register(ctx context.Context, s *Session) (*Session, error) {
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return nil, errors.New("unable to create playback URL token")
	}
	s.token = hex.EncodeToString(token)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.file != "" {
		s.URL = m.origin + "/media/" + s.token
	}
	m.sessions[s.token] = s
	return s, nil
}

func (m *Manager) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Host != strings.TrimPrefix(m.origin, "http://") {
		http.NotFound(w, r)
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/media/")
	m.mu.Lock()
	s := m.sessions[token]
	m.mu.Unlock()
	if !strings.HasPrefix(r.URL.Path, "/media/") || s == nil {
		http.NotFound(w, r)
		return
	}
	s.touch()
	s.mu.Lock()
	if s.closed || s.file == "" {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(s.file)
	s.mu.Unlock()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	http.ServeContent(w, r, "video.mp4", info.ModTime(), f)
}

func (s *Session) Close() error {
	if s.manager != nil {
		s.manager.mu.Lock()
		delete(s.manager.sessions, s.token)
		s.manager.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.dir != "" {
		return os.RemoveAll(s.dir)
	}
	return nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		<-m.closeDone
		return m.closeErr
	}
	m.closed = true
	m.cancel()
	m.mu.Unlock()
	serverErr := m.server.Close()
	m.wg.Wait()
	m.mu.Lock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	var errs []error
	if serverErr != nil {
		errs = append(errs, serverErr)
	}
	for _, s := range sessions {
		if err := s.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	m.closeErr = errors.Join(errs...)
	close(m.closeDone)
	return m.closeErr
}

// contentKey derives the AES key that decrypts a protected stream.
func contentKey(pb *model.Playback) ([]byte, error) {
	copyPB := *pb
	copyPB.Protected = true
	derived, err := sdk.ContentKey(&copyPB)
	if err != nil {
		return nil, errors.New("unable to derive playback content key")
	}
	key, err := hex.DecodeString(derived.Hex)
	if err != nil || len(key) != 16 {
		return nil, errors.New("unable to derive playback content key")
	}
	return key, nil
}

var downloadClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: networkTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   networkTimeout,
		ResponseHeaderTimeout: networkTimeout,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConnsPerHost:   8,
	},
}

// downloadToFile streams raw to dst, enforcing limit and ctx cancellation.
// Errors deliberately omit media URLs and secrets.
func downloadToFile(ctx context.Context, raw, dst string, limit int64) error {
	if !validURL(raw) {
		return ErrUnsupported
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return ErrUnsupported
	}
	resp, err := downloadClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errors.New("unable to download the stream")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errors.New("the media server rejected the request")
	}
	if resp.ContentLength > limit {
		return errors.New("prepared media exceeds disk size limit")
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return errors.New("unable to store the downloaded stream")
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	closeErr := f.Close()
	if copyErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errors.New("unable to download the stream")
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if n > limit {
		return errors.New("prepared media exceeds disk size limit")
	}
	if closeErr != nil {
		return errors.New("unable to store the downloaded stream")
	}
	if n == 0 {
		return errors.New("downloaded stream produced no playable media")
	}
	return nil
}

func (m *Manager) prepareDirectPrefetch(ctx context.Context, s *Session, rawURL string) (*Session, error) {
	dir, err := os.MkdirTemp("", "hongguo-playback-")
	if err != nil {
		return nil, errors.New("unable to create playback temporary directory")
	}
	s.dir, s.file = dir, filepath.Join(dir, "video.mp4")
	success := false
	defer func() {
		if !success {
			_ = s.Close()
		}
	}()
	if err := downloadToFile(ctx, rawURL, s.file, m.maxBytes); err != nil {
		return nil, err
	}
	registered, err := m.register(ctx, s)
	if err != nil {
		return nil, err
	}
	success = true
	return registered, nil
}

// download reads a whole stream into memory, bounded by limit, so it can be
// decrypted in place before it is stored and served.
func download(ctx context.Context, raw string, limit int64) ([]byte, error) {
	if !validURL(raw) {
		return nil, ErrUnsupported
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, ErrUnsupported
	}
	resp, err := downloadClient.Do(req)
	if err != nil {
		return nil, errors.New("unable to download the stream")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, errors.New("the media server rejected the request")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, errors.New("unable to download the stream")
	}
	if int64(len(data)) > limit {
		return nil, errors.New("the stream is too large to prepare on this device")
	}
	return data, nil
}
