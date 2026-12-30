package smtpd

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"
)

// buildTLSConfig turns the operator's mode choice into a *tls.Config.
//
// A nil result means "no TLS" and is not an error: go-smtp advertises STARTTLS
// if and only if Server.TLSConfig is non-nil, so nil is how TLSOff stops the
// capability from being announced.
//
// Every failure path returns an error rather than degrading to plaintext. An
// operator who configured TLS and silently got a cleartext port would have no
// way to notice.
func buildTLSConfig(cfg Config) (*tls.Config, error) {
	switch cfg.TLSMode {
	case TLSOff:
		return nil, nil

	case TLSStartTLS, TLSImplicit:
		if cfg.TLSCert == "" || cfg.TLSKey == "" {
			return nil, fmt.Errorf("tls mode %q requires both a certificate and a key", cfg.TLSMode)
		}

		log := cfg.Logger
		if log == nil {
			log = slog.Default()
		}

		reloader, err := newCertReloader(cfg.TLSCert, cfg.TLSKey, log)
		if err != nil {
			return nil, err
		}
		return &tls.Config{
			GetCertificate: reloader.GetCertificate,
			MinVersion:     tls.VersionTLS12,
		}, nil

	default:
		return nil, fmt.Errorf("unknown tls mode %q (want %q, %q, or %q)",
			cfg.TLSMode, TLSOff, TLSStartTLS, TLSImplicit)
	}
}

// certReloader serves a TLS certificate loaded from disk and reloads it when
// the underlying files change, so a cert-manager renewal (or any other
// out-of-band rewrite of the cert/key pair) takes effect without a process
// restart.
//
// The zero value is not usable; construct one with newCertReloader.
type certReloader struct {
	certPath string
	keyPath  string
	log      *slog.Logger

	mu       sync.RWMutex
	cert     *tls.Certificate
	certStat statInfo
	keyStat  statInfo
}

// statInfo is the subset of os.FileInfo certReloader compares across calls to
// detect a rewrite, in place of filesystem change notification: a Kubernetes
// Secret mount offers none — kubelet renews the certificate by swapping a
// symlink, and os.Stat follows a symlink transparently, so the new target's
// mtime and size are what get observed here.
//
// This assumes a rewrite changes at least one of mtime or size. Two writes
// landing within the same mtime tick that happen to also produce a
// same-sized file would not be told apart until a later, distinguishable
// write — a real but narrow gap: a production renewal is a single write,
// hours or days apart from the last one, and that's exactly what a
// cert-manager renewal does.
type statInfo struct {
	modTime time.Time
	size    int64
}

// changed reports whether s and other describe different file states. The
// modification time is compared with Equal rather than ==: == also compares
// time.Time's Location pointer and monotonic reading, either of which can
// differ between two stats of the very same, unchanged file without the
// represented instant differing at all.
func (s statInfo) changed(other statInfo) bool {
	return s.size != other.size || !s.modTime.Equal(other.modTime)
}

// newCertReloader loads the certificate/key pair once, failing exactly like
// the previous tls.LoadX509KeyPair call did: the daemon must never come up
// offering STARTTLS or implicit TLS without a certificate to serve.
func newCertReloader(certPath, keyPath string, log *slog.Logger) (*certReloader, error) {
	// Stat before loading, matching GetCertificate's own ordering below: if
	// the pair is rewritten in the gap between the two calls, the cached
	// stats end up describing an older file state than what was actually
	// loaded, so the discrepancy is caught (and just costs one spurious
	// reload) on the very next call rather than being caught late — stating
	// after loading would let the cached stats describe a NEWER file than
	// the content actually loaded, which reads as "already up to date" and
	// suppresses a legitimate reload until some later rewrite happens to
	// change the stats again.
	certStat, err := statFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("stat tls certificate: %w", err)
	}
	keyStat, err := statFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("stat tls key: %w", err)
	}

	cert, err := loadCertificate(certPath, keyPath)
	if err != nil {
		return nil, err
	}

	return &certReloader{
		certPath: certPath,
		keyPath:  keyPath,
		log:      log,
		cert:     cert,
		certStat: certStat,
		keyStat:  keyStat,
	}, nil
}

// GetCertificate implements tls.Config.GetCertificate. It stats both files on
// every call and only re-reads them when something changed, so the common
// case — nothing renewed since the last handshake — costs two stat(2) calls
// and no disk read. Handshakes are bounded by the connection caps (see
// server.go), so paying that cost per handshake is fine.
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.RLock()
	cert, certStat, keyStat := r.cert, r.certStat, r.keyStat
	r.mu.RUnlock()

	newCertStat, err := statFile(r.certPath)
	if err != nil {
		// The file being briefly missing mid-swap is expected, not broken:
		// log it quietly and keep serving what's cached.
		r.log.Warn("stat tls certificate file", slog.String("file", r.certPath), slog.String("error", err.Error()))
		return cert, nil
	}
	newKeyStat, err := statFile(r.keyPath)
	if err != nil {
		r.log.Warn("stat tls key file", slog.String("file", r.keyPath), slog.String("error", err.Error()))
		return cert, nil
	}

	if !newCertStat.changed(certStat) && !newKeyStat.changed(keyStat) {
		return cert, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	// Another goroutine may have already reloaded while we were stating the
	// files or waiting for the write lock; if so there is nothing to do.
	if !newCertStat.changed(r.certStat) && !newKeyStat.changed(r.keyStat) {
		return r.cert, nil
	}

	newCert, err := loadCertificate(r.certPath, r.keyPath)
	if err != nil {
		// Deliberately leave certStat/keyStat untouched: the files on disk
		// still don't match what's cached, so every subsequent handshake
		// retries the reload and logs again until they become consistent.
		// Visibility over quiet failure. Log file names only, never
		// certificate or key contents.
		r.log.Error("reload tls certificate",
			slog.String("cert_file", r.certPath), slog.String("key_file", r.keyPath), slog.String("error", err.Error()))
		return r.cert, nil
	}

	r.cert, r.certStat, r.keyStat = newCert, newCertStat, newKeyStat
	return r.cert, nil
}

// loadCertificate reads the certificate/key pair from disk. Since Go 1.23,
// tls.LoadX509KeyPair already populates Leaf (this module is on 1.27.5), but
// the explicit parse below is kept as a belt-and-braces guard: it's what
// actually guarantees Leaf is non-nil for GetCertificate's callers — and this
// package's tests, which read the serial off it without a handshake —
// regardless of that stdlib behaviour.
func loadCertificate(certPath, keyPath string) (*tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("loading tls certificate: %w", err)
	}

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("parsing tls certificate: %w", err)
	}
	cert.Leaf = leaf

	return &cert, nil
}

// statFile reads the subset of file metadata certReloader uses to detect a
// rewrite.
func statFile(path string) (statInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return statInfo{}, err
	}
	return statInfo{modTime: info.ModTime(), size: info.Size()}, nil
}

// Listen opens the SMTP listener for cfg.
//
// Only TLSImplicit wraps the socket. In TLSStartTLS the socket stays plaintext
// and the upgrade happens inside the SMTP dialogue, which is why both modes can
// share one certificate but not one listener.
//
// The accept-time controls (limitedListener, server.go) are layered
// beneath tls.NewListener, never above it. tls.NewListener.Accept wraps
// whatever net.Conn its underlying listener returns inside a fresh *tls.Conn
// of its own construction, so go-smtp always receives a genuine *tls.Conn in
// implicit mode no matter what limitedListener hands it underneath. Layering
// the other way around — accepting through the TLS listener and then
// wrapping its output — would hide that *tls.Conn behind limitedListener's
// wrapper, and port 465 would then advertise STARTTLS on an
// already-encrypted connection.
func Listen(cfg Config) (net.Listener, error) {
	tlsCfg, err := buildTLSConfig(cfg)
	if err != nil {
		return nil, err
	}

	lim, err := newLimiter(cfg.RatePerMinute, cfg.RateBurst)
	if err != nil {
		return nil, fmt.Errorf("configuring SMTP connection limit: %w", err)
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("listening on %s: %w", cfg.Addr, err)
	}

	log := cfg.Logger
	if log == nil {
		// Listen(cfg) can be, and in tests often is, called without going
		// through a Server (see Config.Logger's doc comment). Falling back
		// here rather than passing nil keeps limitedListener's refusal
		// logging (see server.go) from being a nil-logger panic waiting to
		// happen for any such caller.
		log = slog.Default()
	}

	limited := newLimitedListener(ln, lim, log,
		cfg.MaxConcurrentConnections, cfg.MaxConnectionsPerIP, cfg.MaxConnectionLifetime)

	if cfg.TLSMode == TLSImplicit {
		return tls.NewListener(limited, tlsCfg), nil
	}
	return limited, nil
}
