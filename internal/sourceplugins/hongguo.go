package sourceplugins

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
	"github.com/shi747826/mygo-plugin-hongguo/internal/account"
	"github.com/shi747826/mygo-plugin-hongguo/internal/danmaku"
	catalog "github.com/shi747826/mygo-plugin-hongguo/internal/hongguocatalog"
	"github.com/shi747826/mygo-plugin-hongguo/internal/playback"
	"github.com/shi747826/mygo-plugin-hongguo/pluginapi"
	"sync"
	"time"
)

type hongguoCatalog interface {
	Discover(context.Context, string, string) (catalog.Page, error)
	Search(context.Context, string, string) (catalog.Page, error)
	Rank(context.Context) (catalog.Page, error)
	Detail(context.Context, string) (catalog.Series, []catalog.Episode, error)
	Seasons(context.Context, string) ([]catalog.Series, error)
	Covers(context.Context, []string) (map[string]string, error)
	Calendar(context.Context, int) (map[string]catalog.UpcomingEntry, error)
	Playback(context.Context, string) (*model.Playback, error)
	ResetDevice(context.Context) error
}
type cueReader interface {
	Fetch(context.Context, string, string) ([]danmaku.Cue, error)
}

type danmakuCacheEntry struct {
	cues []pluginapi.Cue
	at   time.Time
}

const (
	danmakuCacheTTL   = 10 * time.Minute
	danmakuCacheLimit = 32
)

// Hongguo owns all source-specific state, including prepared media and account
// credentials. Close must be called after Serve returns.
type Hongguo struct {
	catalog      hongguoCatalog
	player       *playback.Manager
	cues         cueReader
	mu           sync.Mutex
	sessions     map[string]*playback.Session
	order        []string
	closed       bool
	account      *hongguoAccount
	resetMu      sync.Mutex
	resetDone    chan struct{}
	resetErr     error
	danmakuMu    sync.Mutex
	danmakuCache map[string]danmakuCacheEntry
}

func NewHongguo(dataDir, ffmpeg string) (*Hongguo, error) {
	c, err := catalog.New(dataDir)
	if err != nil {
		return nil, err
	}
	dev, err := account.LoadOrCreateDevice(dataDir)
	if err != nil {
		return nil, err
	}
	reader, err := danmaku.New(danmaku.Options{Identity: &danmaku.Identity{DeviceID: dev.DeviceID, InstallID: dev.InstallID, CDID: dev.CDID, OpenUDID: dev.OpenUDID}})
	if err != nil {
		return nil, err
	}
	acct, err := newHongguoAccount(dataDir)
	if err != nil {
		return nil, err
	}
	player, err := playback.New(ffmpeg)
	if err != nil {
		return nil, err
	}
	return &Hongguo{catalog: c, player: player, cues: reader, sessions: map[string]*playback.Session{}, account: acct}, nil
}

func (h *Hongguo) Handle(ctx context.Context, method string, raw json.RawMessage) (value any, err error) {
	defer func() { err = classify(err) }()
	p, err := params(raw)
	if err != nil {
		return nil, err
	}
	switch method {
	case "Ping":
		return 2, nil
	case "Discover":
		return h.catalog.Discover(ctx, p.Channel, p.Cursor)
	case "Search":
		return h.catalog.Search(ctx, p.Search.Query, p.Search.Cursor)
	case "Rank":
		return h.catalog.Rank(ctx)
	case "Detail":
		s, e, err := h.catalog.Detail(ctx, p.ID)
		return pluginapi.DetailResult{Series: s, Episodes: e}, err
	case "Seasons":
		return h.catalog.Seasons(ctx, p.ID)
	case "Covers":
		return h.catalog.Covers(ctx, p.IDs)
	case "Calendar":
		return h.catalog.Calendar(ctx, p.Days)
	case "ResetDevice":
		return nil, h.resetDeviceOnce(ctx)
	case "Resolve":
		return h.resolveWithOptions(ctx, p.ID, p.Quality, p.Prefetch)
	case "Release":
		return nil, h.release(p.SessionID)
	case "Danmaku":
		return h.danmaku(ctx, p.SeriesID, p.ID)
	default:
		if h.account != nil {
			return h.account.handle(ctx, method, raw)
		}
		return nil, pluginapi.ErrUnsupported
	}
}

func (h *Hongguo) resetDeviceOnce(ctx context.Context) error {
	h.resetMu.Lock()
	if done := h.resetDone; done != nil {
		h.resetMu.Unlock()
		select {
		case <-done:
			h.resetMu.Lock()
			err := h.resetErr
			h.resetMu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan struct{})
	h.resetDone = done
	h.resetErr = nil
	h.resetMu.Unlock()

	err := h.catalog.ResetDevice(ctx)
	h.resetMu.Lock()
	h.resetErr = err
	h.resetDone = nil
	close(done)
	h.resetMu.Unlock()
	return err
}

func (h *Hongguo) danmaku(ctx context.Context, seriesID, episodeID string) ([]pluginapi.Cue, error) {
	key := seriesID + "\x00" + episodeID
	now := time.Now()
	h.danmakuMu.Lock()
	if entry, ok := h.danmakuCache[key]; ok && now.Sub(entry.at) <= danmakuCacheTTL {
		out := append([]pluginapi.Cue(nil), entry.cues...)
		h.danmakuMu.Unlock()
		return out, nil
	}
	h.danmakuMu.Unlock()

	cues, err := h.cues.Fetch(ctx, seriesID, episodeID)
	out := make([]pluginapi.Cue, 0, len(cues))
	for _, v := range cues {
		out = append(out, pluginapi.Cue{Time: v.Time, Text: v.Text})
	}
	if err == nil {
		h.danmakuMu.Lock()
		if h.danmakuCache == nil {
			h.danmakuCache = map[string]danmakuCacheEntry{}
		}
		if len(h.danmakuCache) >= danmakuCacheLimit {
			var oldestKey string
			var oldestAt time.Time
			for k, v := range h.danmakuCache {
				if oldestKey == "" || v.at.Before(oldestAt) {
					oldestKey, oldestAt = k, v.at
				}
			}
			if oldestKey != "" {
				delete(h.danmakuCache, oldestKey)
			}
		}
		h.danmakuCache[key] = danmakuCacheEntry{cues: append([]pluginapi.Cue(nil), out...), at: time.Now()}
		h.danmakuMu.Unlock()
	}
	return out, err
}

func (h *Hongguo) resolve(ctx context.Context, id, quality string) (pluginapi.Media, error) {
	return h.resolveWithOptions(ctx, id, quality, false)
}

func (h *Hongguo) resolveWithOptions(ctx context.Context, id, quality string, prefetch bool) (pluginapi.Media, error) {
	pb, err := h.catalog.Playback(ctx, id)
	if errors.Is(err, sdk.ErrAnonymousLimited) || errors.Is(err, sdk.ErrDeviceRejected) {
		if e := h.resetDeviceOnce(ctx); e != nil {
			return pluginapi.Media{}, e
		}
		pb, err = h.catalog.Playback(ctx, id)
	}
	// Protected playback deliberately returns both a model and ErrDRMProtected.
	if err != nil && !errors.Is(err, sdk.ErrDRMProtected) {
		return pluginapi.Media{}, err
	}
	if pb == nil {
		return pluginapi.Media{}, pluginapi.ErrContentUnavailable
	}
	s, err := h.player.PrepareWithOptions(ctx, pb, quality, prefetch)
	if err != nil {
		return pluginapi.Media{}, err
	}
	token := make([]byte, 24)
	if _, err = rand.Read(token); err != nil {
		_ = s.Close()
		return pluginapi.Media{}, fmt.Errorf("cannot allocate media session")
	}
	sid := hex.EncodeToString(token)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		_ = s.Close()
		return pluginapi.Media{}, pluginapi.ErrClosed
	}
	if h.sessions == nil {
		h.sessions = map[string]*playback.Session{}
	}
	// A crashed or forgetful host cannot accumulate unlimited temporary files.
	// Evict the least recently accessed session so an active stream is never dropped.
	if len(h.order) >= 16 {
		evictIdx := 0
		oldestAccess := h.sessions[h.order[0]].LastAccess()
		for i := 1; i < len(h.order); i++ {
			if at := h.sessions[h.order[i]].LastAccess(); at.Before(oldestAccess) {
				oldestAccess = at
				evictIdx = i
			}
		}
		old := h.order[evictIdx]
		h.order = append(h.order[:evictIdx], h.order[evictIdx+1:]...)
		_ = h.sessions[old].Close()
		delete(h.sessions, old)
	}
	h.sessions[sid] = s
	h.order = append(h.order, sid)
	qualities := []string{}
	seen := map[string]bool{}
	for _, v := range pb.Streams {
		if v.Definition != "" && !seen[v.Definition] {
			seen[v.Definition] = true
			qualities = append(qualities, v.Definition)
		}
	}
	return pluginapi.Media{URL: s.URL, Definition: s.Definition, Qualities: qualities, SessionID: sid}, nil
}
func (h *Hongguo) release(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.sessions[id]; s != nil {
		delete(h.sessions, id)
		for i, v := range h.order {
			if v == id {
				h.order = append(h.order[:i], h.order[i+1:]...)
				break
			}
		}
		return s.Close()
	}
	return nil
}
func (h *Hongguo) Close() error {
	h.mu.Lock()
	h.closed = true
	h.sessions = nil
	h.order = nil
	h.mu.Unlock()
	if h.player != nil {
		return h.player.Close()
	}
	return nil
}
