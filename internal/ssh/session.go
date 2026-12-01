package ssh

import (
	"context"
	"fmt"
	"sync"
	"time"

	"gokin/internal/logging"
)

// SessionInfo represents information about an active SSH session.
type SessionInfo struct {
	Key       string // "user@host:port"
	Host      string
	Port      int
	User      string
	Connected bool
	LastUse   time.Time
	IdleTime  time.Duration
}

// SessionManager manages persistent SSH sessions with connection pooling.
type SessionManager struct {
	sessions map[string]*SSHClient // key: "user@host:port"
	mu       sync.RWMutex
	maxIdle  time.Duration // Auto-close idle sessions
	stopCh   chan struct{} // Stop cleanup goroutine
	stopOnce sync.Once     // Guard against double-close on Stop
	doneCh   chan struct{}
	stopped  bool
	started  bool
}

// NewSessionManager creates a session manager.
func NewSessionManager() *SessionManager {
	return &SessionManager{
		sessions: make(map[string]*SSHClient),
		maxIdle:  15 * time.Minute, // Default 15 minute idle timeout
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
}

// Start only after the first successful connection. Registries are frequently
// cloned/rebuilt without using SSH; constructing an unused tool must not keep
// its manager reachable forever through an unnecessary cleanup goroutine.
// Caller owns m.mu, which also serializes startup against Stop.
func (m *SessionManager) startCleanupLocked() {
	if m.started {
		return
	}
	m.started = true
	// The recover guard is important: a panic in
	// CleanupIdle (e.g., from a buggy SSHClient.Close in a future change)
	// would silently kill the loop and leave idle sessions accumulating
	// for the rest of the process lifetime, with zero log signal.
	go func() {
		defer close(m.doneCh)
		defer func() {
			if r := recover(); r != nil {
				logging.Error("ssh cleanup loop panicked", "panic", r)
			}
		}()
		m.cleanupLoop()
	}()
}

// SetMaxIdle sets the maximum idle time before a session is closed.
func (m *SessionManager) SetMaxIdle(d time.Duration) {
	m.mu.Lock()
	m.maxIdle = d
	m.mu.Unlock()
}

// GetOrCreate returns existing session or creates new one.
func (m *SessionManager) GetOrCreate(ctx context.Context, config *SSHConfig) (*SSHClient, error) {
	if config.SystemSSH && config.system == nil {
		var err error
		config, err = PrepareSystemConfig(ctx, config)
		if err != nil {
			return nil, err
		}
	}
	// Build session key
	_, user, port := config.Destination()
	key := fmt.Sprintf("%s@%s:%d", user, config.Host, port)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return nil, fmt.Errorf("SSH session manager is stopped")
	}
	fingerprint := config.connectionFingerprint()
	if config.system != nil {
		for sessionKey, client := range m.sessions {
			if (sessionKey == key || sameSSHProfile(client.config, config)) && client.latestResolution > config.system.resolution && client.config.connectionFingerprint() != fingerprint {
				return nil, fmt.Errorf("SSH profile changed after this operation was prepared")
			}
		}
	}
	for sessionKey, client := range m.sessions {
		if sessionKey != key && !sameSSHProfile(client.config, config) {
			continue
		}
		// A profile can change its resolved destination or identity while its
		// input alias and explicit selectors remain the same.
		if sessionKey == key && client.config.connectionFingerprint() == fingerprint && client.IsConnected() {
			if config.system != nil {
				client.latestResolution = max(client.latestResolution, config.system.resolution)
			}
			m.startCleanupLocked()
			return client, nil
		}
		_ = client.retire()
		delete(m.sessions, sessionKey)
	}

	// Create new client
	client := NewSSHClient(config)
	if err := client.Connect(ctx); err != nil {
		return nil, err
	}

	m.sessions[key] = client
	m.startCleanupLocked()
	logging.Info("created new SSH session", "key", key)
	return client, nil
}

func sameSSHProfile(old, next *SSHConfig) bool {
	return old.system != nil && next.system != nil && old.Host == next.Host && old.User == next.User && old.Port == next.Port
}

// Get returns an existing session if it exists and is connected.
func (m *SessionManager) Get(key string) (*SSHClient, bool) {
	m.mu.RLock()
	client, exists := m.sessions[key]
	m.mu.RUnlock()

	if !exists {
		return nil, false
	}

	if !client.IsConnected() {
		return nil, false
	}

	return client, true
}

// Close closes a specific session.
func (m *SessionManager) Close(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	client, exists := m.sessions[key]
	if !exists {
		return fmt.Errorf("session not found: %s", key)
	}

	err := client.retire()
	delete(m.sessions, key)
	logging.Info("closed SSH session", "key", key)
	return err
}

// CloseAll closes all sessions.
func (m *SessionManager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for key, client := range m.sessions {
		if err := client.retire(); err != nil {
			logging.Warn("error closing SSH session", "key", key, "error", err)
		}
	}
	m.sessions = make(map[string]*SSHClient)
	logging.Info("closed all SSH sessions")
}

// CleanupIdle closes sessions idle longer than maxIdle.
func (m *SessionManager) CleanupIdle() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	cleaned := 0
	now := time.Now()

	for key, client := range m.sessions {
		idleTime := now.Sub(client.LastUse())
		if idleTime > m.maxIdle {
			logging.Info("closing idle SSH session", "key", key, "idle", idleTime)
			_ = client.retire()
			delete(m.sessions, key)
			cleaned++
		}
	}

	return cleaned
}

// cleanupLoop periodically cleans up idle sessions.
func (m *SessionManager) cleanupLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			cleaned := m.CleanupIdle()
			if cleaned > 0 {
				logging.Debug("cleaned up idle SSH sessions", "count", cleaned)
			}
		case <-m.stopCh:
			return
		}
	}
}

// Stop stops the cleanup goroutine and closes all sessions.
// Safe to call multiple times — close(stopCh) is guarded by sync.Once.
func (m *SessionManager) Stop() {
	m.stopOnce.Do(func() {
		m.mu.Lock()
		m.stopped = true
		close(m.stopCh)
		if !m.started {
			close(m.doneCh)
		}
		m.mu.Unlock()
	})
	m.CloseAll()
	<-m.doneCh
}

// List returns all active sessions.
func (m *SessionManager) List() []SessionInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()

	now := time.Now()
	infos := make([]SessionInfo, 0, len(m.sessions))

	for key, client := range m.sessions {
		lastUse := client.LastUse()
		_, user, port := client.config.Destination()
		infos = append(infos, SessionInfo{
			Key:       key,
			Host:      client.config.Host,
			Port:      port,
			User:      user,
			Connected: client.IsConnected(),
			LastUse:   lastUse,
			IdleTime:  now.Sub(lastUse),
		})
	}

	return infos
}

// Count returns the number of active sessions.
func (m *SessionManager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}
