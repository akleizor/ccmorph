package gatewayd

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/bridge"
)

// TargetCacheConfig configures one resolver and owns its backend holds.
// Gateway acquires a non-native gateway target. Its Release ends the backend
// hold; a non-nil liveness probe also opts that hold into idle eviction.
type TargetCacheConfig struct {
	StateDir, ProfileDirs, Core, CoreVersion, LogPath string
	AnthropicBase                                     *url.URL
	Gateway                                           func(context.Context, agentproxy.Target, agentproxy.Pick) (agentproxy.Target, func() bool, error)
	CacheGateway                                      bool // The session caches daemon leases; the server leases per request.
	GatewayIdle                                       time.Duration
	Now                                               func() time.Time
	AfterFunc                                         func(time.Duration, func()) *time.Timer
}

// TargetCache owns one cached backend hold per profile. Each successful Resolve
// borrows that hold until the returned target's Release is called.
type TargetCache struct {
	cfg            TargetCacheConfig
	base           url.URL
	mu             sync.Mutex
	draining       bool
	closed         bool
	confMeta       map[string]*CachedConfMeta
	metaLoads      map[string]*metaLoad
	entries        map[string]*cachedTarget
	inFlight       int
	releasing      int
	releaseDone    chan struct{}
	workWG         sync.WaitGroup // Admit work under mu before closed is set.
	onZeroInFlight func()         // Set before the cache is used.
	ctx            context.Context
	cancel         context.CancelFunc
}

type metaLoad struct {
	done  chan struct{}
	stamp ConfStamp
	err   error
}

type cachedTarget struct {
	stamp             ConfStamp
	once              sync.Once
	t                 agentproxy.Target
	err               error
	at                time.Time
	bridge            heldBridge
	gatewayDead       func() bool
	inFlight          int
	evicted, released bool
	idle              *time.Timer
	generation        uint64
	lastUse           time.Time
}

// NewTargetCache constructs a cache with independent ownership of its default URL.
func NewTargetCache(cfg TargetCacheConfig) *TargetCache {
	base := defaultAnthropicURL
	if cfg.AnthropicBase != nil {
		base = *cfg.AnthropicBase
	}
	if cfg.ProfileDirs == "" {
		cfg.ProfileDirs = filepath.Join(cfg.StateDir, "profiles")
	}
	if cfg.LogPath == "" {
		cfg.LogPath = os.DevNull
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.AfterFunc == nil {
		cfg.AfterFunc = time.AfterFunc
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &TargetCache{cfg: cfg, base: base, confMeta: map[string]*CachedConfMeta{}, metaLoads: map[string]*metaLoad{}, entries: map[string]*cachedTarget{}, ctx: ctx, cancel: cancel}
}

func statConfStamp(dir, name string) (ConfStamp, error) {
	if !profile.ValidName(name) {
		return ConfStamp{}, fmt.Errorf("invalid profile name %q", name)
	}
	st, err := os.Stat(filepath.Join(dir, name+".conf"))
	if errors.Is(err, os.ErrNotExist) {
		return ConfStamp{}, fmt.Errorf("profile %q: %w", name, os.ErrNotExist)
	}
	if err != nil {
		return ConfStamp{}, err
	}
	return ConfStamp{ModUnixNano: st.ModTime().UnixNano(), Size: st.Size()}, nil
}

// InFlight counts admitted uses, including evicted and uncached targets.
func (c *TargetCache) InFlight() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inFlight
}

func (c *TargetCache) stopAccepting() {
	c.mu.Lock()
	c.draining = true
	c.mu.Unlock()
}

// Cancel stops new acquisitions and cancels pending ones without waiting.
func (c *TargetCache) Cancel() {
	c.mu.Lock()
	c.draining = true
	c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}
}

func (c *TargetCache) finishUse() {
	c.mu.Lock()
	c.inFlight--
	empty := c.inFlight == 0
	c.mu.Unlock()
	if empty && c.onZeroInFlight != nil {
		c.onZeroInFlight()
	}
}

// Resolve acquires a target use. Call Release when the request, including its
// response stream, is finished. Releases are idempotent.
func (c *TargetCache) Resolve(pick agentproxy.Pick) (agentproxy.Target, error) {
	meta, e, err := c.checkout(pick)
	if err != nil {
		return agentproxy.Target{}, err
	}
	defer c.workWG.Done()
	if e == nil {
		t, _, err := c.build(meta, pick)
		if err != nil {
			c.finishUse()
			return t, err
		}
		release := t.Release
		t.Release = sync.OnceFunc(func() {
			defer c.finishUse()
			if release != nil {
				c.mu.Lock()
				release := c.trackReleaseLocked(context.Background(), func(context.Context) { release() })
				c.mu.Unlock()
				release()
			}
		})
		if err := c.ctx.Err(); err != nil {
			t.Release()
			return agentproxy.Target{}, err
		}
		return t, nil
	}

	e.once.Do(func() { c.populate(e, meta, pick) })
	release := sync.OnceFunc(func() { c.releaseUse(pick.Word, e) })
	if e.err != nil {
		release()
		return agentproxy.Target{}, e.err
	}
	if err := c.ctx.Err(); err != nil {
		release()
		return agentproxy.Target{}, err
	}
	t := e.t
	if e.gatewayDead != nil {
		if _, err := t.Spec().AdapterModel(pick); err != nil {
			release()
			return agentproxy.Target{}, err
		}
	}
	t.Release = release
	return t, nil
}

func (c *TargetCache) checkout(pick agentproxy.Pick) (*CachedConfMeta, *cachedTarget, error) {
	var release func()
	c.mu.Lock()
	defer func() {
		c.mu.Unlock()
		if release != nil {
			release()
		}
	}()
	name := pick.Word
	meta, stamp, err := c.confMetaLocked(name)
	if c.draining || c.closed {
		return nil, nil, err
	}
	e := c.entries[name]
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || (e != nil && stamp != (ConfStamp{}) && e.stamp != stamp) {
			release = c.trackReleaseLocked(context.Background(), c.evictLocked(name))
		}
		return nil, nil, err
	}
	if c.needsRefresh(e, stamp, pick.RefreshHost) {
		release = c.trackReleaseLocked(context.Background(), c.evictLocked(name))
		e = nil
	}
	c.inFlight++
	c.workWG.Add(1)
	if isGateway(meta.Type) && !c.cfg.CacheGateway {
		return meta, nil, nil
	}
	if e == nil {
		e = &cachedTarget{stamp: stamp}
		c.entries[name] = e
	}
	e.cancelIdleLocked()
	e.inFlight++
	return meta, e, nil
}

// confMetaLocked returns with c.mu held, but drops it while loading metadata
// or waiting on another request for the same profile. Each wake-up rechecks
// the current stamp before admitting a target use.
func (c *TargetCache) confMetaLocked(name string) (*CachedConfMeta, ConfStamp, error) {
	var completed *metaLoad
	for !c.draining && !c.closed {
		stamp, err := statConfStamp(c.cfg.StateDir, name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				delete(c.confMeta, name)
			}
			return nil, stamp, err
		}
		if meta := c.confMeta[name]; meta != nil && meta.Stamp == stamp {
			return meta, stamp, nil
		}
		if completed != nil && completed.stamp == stamp && completed.err != nil {
			return nil, stamp, completed.err
		}
		if load := c.metaLoads[name]; load != nil {
			c.mu.Unlock()
			select {
			case <-load.done:
			case <-c.ctx.Done():
			}
			c.mu.Lock()
			completed = load
		} else {
			completed = c.loadMetaLocked(name, stamp)
		}
	}
	return nil, ConfStamp{}, errors.New("target cache closed")
}

func (c *TargetCache) loadMetaLocked(name string, stamp ConfStamp) *metaLoad {
	load := &metaLoad{done: make(chan struct{}), stamp: stamp}
	c.metaLoads[name] = load
	c.mu.Unlock()
	meta, err := loadProfileTargetMeta(c.cfg.StateDir, c.cfg.ProfileDirs, name, stamp)
	c.mu.Lock()
	if c.metaLoads[name] == load {
		delete(c.metaLoads, name)
		if !c.draining && !c.closed {
			if current, statErr := statConfStamp(c.cfg.StateDir, name); statErr == nil && current == stamp {
				load.err = err
				if err == nil {
					c.confMeta[name] = meta
				} else {
					delete(c.confMeta, name)
				}
			}
		}
	}
	close(load.done)
	return load
}

func isGateway(typ string) bool { return typ == "apikey" || typ == "proxy" }

func (c *TargetCache) needsRefresh(e *cachedTarget, stamp ConfStamp, host string) bool {
	if e == nil || e.stamp != stamp {
		return true
	}
	age := c.cfg.Now().Sub(e.at)
	return (e.err != nil && age > FailureKept) ||
		(e.t.OAuth != "" && age > SubTokenKept) || BridgeGone(e.bridge.b) ||
		(e.gatewayDead != nil && e.gatewayDead()) ||
		(host != "" && e.t.Base != nil && e.t.Base.Host == host)
}

func (c *TargetCache) build(meta *CachedConfMeta, pick agentproxy.Pick) (agentproxy.Target, func() bool, error) {
	t, err := targetFromMeta(meta, c.base)
	if err != nil {
		return agentproxy.Target{}, nil, err
	}
	t, native, err := prepareGatewayTarget(meta.Env, t, pick.Word)
	if err != nil || native {
		return t, nil, err
	}
	if c.cfg.Gateway == nil {
		return agentproxy.Target{}, nil, errors.New("no gateway adapter configured")
	}
	return c.cfg.Gateway(c.ctx, t, pick)
}

func (c *TargetCache) populate(e *cachedTarget, meta *CachedConfMeta, pick agentproxy.Pick) {
	var t agentproxy.Target
	var hb heldBridge
	var dead func() bool
	var err error
	if isGateway(meta.Type) {
		t, dead, err = c.build(meta, pick)
	} else {
		t, err = targetFromMeta(meta, c.base)
		if err == nil {
			t, hb.b, hb.auth, err = resolveNonGatewayTarget(c.ctx, meta.Type, meta.Env, t, c.cfg.StateDir,
				c.cfg.ProfileDirs, c.cfg.Core, c.cfg.CoreVersion, c.cfg.LogPath, pick.Word, ClaudeAuthCmd)
		}
	}
	c.mu.Lock()
	// Every admitted caller holds a use until once.Do returns. If Close
	// evicted e during this build, the final releaseUse detaches this hold.
	e.t, e.err, e.at, e.bridge, e.gatewayDead = t, err, c.cfg.Now(), hb, dead
	c.mu.Unlock()
}

func (e *cachedTarget) cancelIdleLocked() {
	e.generation++
	if e.idle != nil {
		e.idle.Stop()
		e.idle = nil
	}
}

func (e *cachedTarget) detachLocked() func(context.Context) {
	if !e.evicted || e.inFlight != 0 || e.released {
		return nil
	}
	e.released = true
	return func(ctx context.Context) {
		e.bridge.b.ReleaseContext(ctx, e.bridge.auth)
		if e.t.Release != nil {
			e.t.Release()
		}
	}
}

func (c *TargetCache) evictLocked(name string) func(context.Context) {
	e := c.entries[name]
	if e == nil {
		return nil
	}
	delete(c.entries, name)
	e.evicted = true
	e.cancelIdleLocked()
	return e.detachLocked()
}

// Register a release before dropping mu so Close can join it, even after
// acquisitions are no longer admitted to workWG.
func (c *TargetCache) trackReleaseLocked(ctx context.Context, release func(context.Context)) func() {
	if release == nil {
		return nil
	}
	c.releasing++
	return func() {
		defer func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.releasing--
			if c.releasing == 0 && c.releaseDone != nil {
				close(c.releaseDone)
				c.releaseDone = nil
			}
		}()
		ctx, cancel := context.WithTimeout(ctx, bridge.StopWaitBudget)
		defer cancel()
		release(ctx)
	}
}

func (c *TargetCache) releaseUse(name string, e *cachedTarget) {
	defer c.finishUse()
	c.mu.Lock()
	e.inFlight--
	release := c.trackReleaseLocked(context.Background(), e.detachLocked())
	if e.inFlight == 0 && !c.closed && !e.evicted && e.gatewayDead != nil && c.cfg.GatewayIdle > 0 {
		e.lastUse = c.cfg.Now()
		c.armIdleLocked(name, e, c.cfg.GatewayIdle)
	}
	c.mu.Unlock()
	if release != nil {
		release()
	}
}

func (c *TargetCache) armIdleLocked(name string, e *cachedTarget, delay time.Duration) {
	e.cancelIdleLocked()
	gen := e.generation
	e.idle = c.cfg.AfterFunc(delay, func() { c.releaseIdle(name, e, gen) })
}

func (c *TargetCache) releaseIdle(name string, e *cachedTarget, gen uint64) {
	c.mu.Lock()
	if c.closed || e.generation != gen {
		c.mu.Unlock()
		return
	}
	if remaining := c.cfg.GatewayIdle - c.cfg.Now().Sub(e.lastUse); remaining > 0 {
		c.armIdleLocked(name, e, remaining)
		c.mu.Unlock()
		return
	}
	release := c.trackReleaseLocked(context.Background(), c.evictLocked(name))
	c.mu.Unlock()
	if release != nil {
		release()
	}
}

// Evict drops a profile's metadata and ends its backend hold once drained.
func (c *TargetCache) Evict(name string) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	delete(c.confMeta, name)
	delete(c.metaLoads, name)
	release := c.trackReleaseLocked(context.Background(), c.evictLocked(name))
	c.mu.Unlock()
	if release != nil {
		release()
	}
}

// Close cancels pending acquisitions and evicts all cached targets. It waits
// up to the bridge stop budget for backend work and releases already underway.
// Active streams keep their holds until they release them.
func (c *TargetCache) Close() {
	if c == nil {
		return
	}
	c.closeWithBudget(bridge.StopWaitBudget)
}

func (c *TargetCache) closeWithBudget(budget time.Duration) {
	ctx, releaseCancel := context.WithTimeout(context.Background(), budget)
	defer releaseCancel()
	c.mu.Lock()
	c.draining = true
	if !c.closed {
		c.confMeta = nil
		for name := range c.entries {
			if release := c.trackReleaseLocked(ctx, c.evictLocked(name)); release != nil {
				c.workWG.Go(release)
			}
		}
		c.closed = true
	}
	c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}
	waitForBackendWorkContext(ctx, &c.workWG)
	c.mu.Lock()
	for c.releasing > 0 {
		if c.releaseDone == nil {
			c.releaseDone = make(chan struct{})
		}
		done := c.releaseDone
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
		c.mu.Lock()
	}
	c.mu.Unlock()
}

// Call only after sealing admission to the group.
func waitForBackendWork(wg *sync.WaitGroup) {
	ctx, cancel := context.WithTimeout(context.Background(), bridge.StopWaitBudget)
	defer cancel()
	waitForBackendWorkContext(ctx, wg)
}

func waitForBackendWorkContext(ctx context.Context, wg *sync.WaitGroup) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
