// Package ratelimit implements the shared API and Git credential budget.
package ratelimit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Class string

const (
	Unauthenticated Class = "unauthenticated"
	Authenticated   Class = "authenticated"
	AppInstallation Class = "app_installation"
)

type Config struct {
	Window time.Duration
	Limits map[Class]int
}

func DefaultConfig() Config {
	return Config{Window: time.Hour, Limits: map[Class]int{
		Unauthenticated: 60, Authenticated: 5000, AppInstallation: 5000,
	}}
}

type bucket struct {
	Started time.Time
	Used    int
}

type Decision struct {
	Allowed   bool
	Limit     int
	Remaining int
	Reset     time.Time
	Used      int
	Resource  string
}

// Service is safe for concurrent callers.  When DB is set, each bucket is
// loaded and updated in PostgreSQL so another process can continue the same
// budget after a restart.  The in-memory map remains a fast path and is also
// what unit tests use without a database.
type Service struct {
	DB      *sql.DB
	config  Config
	now     func() time.Time
	mu      sync.Mutex
	buckets map[string]bucket
}

func New(config Config) *Service {
	if config.Window <= 0 {
		config.Window = time.Hour
	}
	if config.Limits == nil {
		config.Limits = DefaultConfig().Limits
	}
	return &Service{config: config, now: time.Now, buckets: make(map[string]bucket)}
}

func NewWithDB(db *sql.DB, config Config) *Service {
	service := New(config)
	service.DB = db
	return service
}

// WithClock makes window-boundary behaviour deterministic for callers and
// tests.  Production leaves the default wall clock in place.
func (s *Service) WithClock(now func() time.Time) *Service {
	if now != nil {
		s.now = now
	}
	return s
}

func CredentialKey(value string) string {
	hash := sha256.Sum256([]byte(value))
	return "credential:" + hex.EncodeToString(hash[:])
}

func SourceKey(value string) string {
	hash := sha256.Sum256([]byte(value))
	return "source:" + hex.EncodeToString(hash[:])
}

func BucketKeys(credential, source string, class Class) []string {
	keys := make([]string, 0, 2)
	if credential != "" {
		keys = append(keys, string(class)+":"+CredentialKey(credential))
		// Authenticated credentials have an independent budget.  This is the
		// compatibility behaviour clients rely on when several users share a
		// NAT address.  Anonymous callers are keyed by source below.
		return keys
	}
	if source == "" {
		source = "unknown"
	}
	keys = append(keys, string(class)+":"+SourceKey(source))
	return keys
}

func (s *Service) Check(ctx context.Context, credential, source string, class Class) (Decision, error) {
	if s == nil {
		return Decision{Allowed: true, Limit: 0, Remaining: 0, Resource: string(class)}, nil
	}
	limit := s.config.Limits[class]
	if limit <= 0 {
		limit = s.config.Limits[Unauthenticated]
	}
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := BucketKeys(credential, source, class)
	states := make([]bucket, len(keys))
	for index, key := range keys {
		state, err := s.load(ctx, key, now)
		if err != nil {
			return Decision{}, err
		}
		if state.Started.IsZero() || now.Sub(state.Started) >= s.config.Window {
			state = bucket{Started: now}
		}
		states[index] = state
	}
	decision := Decision{Allowed: true, Limit: limit, Remaining: limit, Reset: now.Add(s.config.Window), Resource: string(class)}
	for _, state := range states {
		remaining := limit - state.Used
		if remaining < decision.Remaining {
			decision.Remaining = remaining
		}
		if state.Used > decision.Used {
			decision.Used = state.Used
		}
		reset := state.Started.Add(s.config.Window)
		if reset.After(decision.Reset) {
			decision.Reset = reset
		}
		if state.Used >= limit {
			decision.Allowed = false
		}
	}
	if decision.Remaining < 0 {
		decision.Remaining = 0
	}
	if !decision.Allowed {
		return decision, nil
	}
	for index, state := range states {
		state.Used++
		states[index] = state
		if err := s.save(ctx, keys[index], class, state); err != nil {
			return Decision{}, err
		}
	}
	decision.Used++
	decision.Remaining = limit - decision.Used
	if decision.Remaining < 0 {
		decision.Remaining = 0
	}
	return decision, nil
}

// Allow is a convenience form for transports that only need the decision and
// still want the complete headers from the returned Decision.
func (s *Service) Allow(ctx context.Context, credential, source string, class Class) (bool, Decision, error) {
	decision, err := s.Check(ctx, credential, source, class)
	return decision.Allowed, decision, err
}

// Reset removes the selected bucket pair.  Operators and tests can use it for
// an explicit administrative reset without touching credential material.
func (s *Service) Reset(ctx context.Context, credential, source string, class Class) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := BucketKeys(credential, source, class)
	for _, key := range keys {
		delete(s.buckets, key)
		if s.DB != nil {
			if _, err := s.DB.ExecContext(ctx, `DELETE FROM api_rate_limit_buckets WHERE bucket_key = $1`, key); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) load(ctx context.Context, key string, now time.Time) (bucket, error) {
	if s.DB == nil {
		return s.buckets[key], nil
	}
	var started time.Time
	var used int
	err := s.DB.QueryRowContext(ctx, `SELECT window_started_at AS window_started_at, used AS used FROM api_rate_limit_buckets WHERE bucket_key = $1`, key).Scan(&started, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return bucket{Started: now}, nil
	}
	if err != nil {
		return bucket{}, err
	}
	state := bucket{Started: started.UTC(), Used: used}
	s.buckets[key] = state
	return state, nil
}

func (s *Service) save(ctx context.Context, key string, class Class, state bucket) error {
	s.buckets[key] = state
	if s.DB == nil {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO api_rate_limit_buckets (bucket_key, bucket_class, window_started_at, used, updated_at)
VALUES ($1, $2, $3, $4, NOW())
ON CONFLICT (bucket_key) DO UPDATE SET bucket_class = EXCLUDED.bucket_class, window_started_at = EXCLUDED.window_started_at, used = EXCLUDED.used, updated_at = NOW()`,
		key, string(class), state.Started, state.Used)
	return err
}

func (d Decision) RetryAfter(now time.Time) int {
	seconds := int(math.Ceil(d.Reset.Sub(now).Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

func (d Decision) ApplyHeaders(header http.Header, now time.Time) {
	header.Set("X-RateLimit-Limit", strconv.Itoa(d.Limit))
	header.Set("X-RateLimit-Remaining", strconv.Itoa(d.Remaining))
	header.Set("X-RateLimit-Reset", strconv.FormatInt(d.Reset.Unix(), 10))
	header.Set("X-RateLimit-Used", strconv.Itoa(d.Used))
	header.Set("X-RateLimit-Resource", d.Resource)
	if !d.Allowed {
		header.Set("Retry-After", strconv.Itoa(d.RetryAfter(now)))
	}
}

// RequestSource returns a canonical source address without trusting a
// caller-controlled forwarding header.
func RequestSource(r *http.Request) string {
	if r == nil {
		return "unknown"
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}
