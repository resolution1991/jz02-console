package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	adminName        = "admin"
	sessionCookie    = "__Host-jz02-session"
	sessionLifetime  = 4 * time.Hour
	maxSessions      = 16
	passwordRounds   = 600_000
	consoleRounds    = 180_000
	minPasswordRunes = 8
	maxPasswordBytes = 128
	saltBytes        = 16
	pbkdf2Format     = "pbkdf2-sha256"
	randomFormat     = "random-sha256-v1"
	randomBytes      = 32
	loginWindow      = time.Minute
	maxSourceLogins  = 5
	maxTotalLogins   = 12
)

type passwordVerifier struct {
	format string
	rounds int
	salt   [saltBytes]byte
	hash   [sha256.Size]byte
}

type issuedPassword struct {
	Password string `json:"password"`
	Verifier string `json:"verifier"`
}

func issueGeneratedPassword() (issuedPassword, error) {
	var random [randomBytes]byte
	if _, err := rand.Read(random[:]); err != nil {
		return issuedPassword{}, err
	}
	password := base64.RawURLEncoding.EncodeToString(random[:])
	digest := sha256.Sum256([]byte(password))
	return issuedPassword{Password: password, Verifier: fmt.Sprintf("%s$%x", randomFormat, digest)}, nil
}

func derivePassword(password string, salt []byte, rounds int) ([]byte, error) {
	return pbkdf2.Key(sha256.New, password, salt, rounds, sha256.Size)
}

func generateVerifier(input io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(input, maxPasswordBytes+3))
	if err != nil {
		return "", err
	}
	password := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	return encodePasswordVerifier(password, passwordRounds)
}

func validPassword(password string) bool {
	return len(password) <= maxPasswordBytes && utf8.ValidString(password) &&
		utf8.RuneCountInString(password) >= minPasswordRunes && !strings.ContainsAny(password, "\r\n\x00")
}

func encodePasswordVerifier(password string, rounds int) (string, error) {
	if !validPassword(password) {
		return "", fmt.Errorf("provide a single-line UTF-8 password with at least %d characters and at most %d bytes", minPasswordRunes, maxPasswordBytes)
	}
	var salt [saltBytes]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", err
	}
	digest, err := derivePassword(password, salt[:], rounds)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s$%d$%x$%x", pbkdf2Format, rounds, salt, digest), nil
}

func readVerifier(path string) (passwordVerifier, error) {
	raw, err := readBoundedFile(path, 512)
	if err != nil {
		return passwordVerifier{}, err
	}
	return parseVerifier(string(raw))
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return raw, nil
}

func parseVerifier(raw string) (passwordVerifier, error) {
	fields := strings.Split(strings.TrimSpace(raw), "$")
	verifier := passwordVerifier{format: fields[0]}
	var hashText string
	switch verifier.format {
	case pbkdf2Format:
		if len(fields) != 4 || len(fields[2]) != hex.EncodedLen(len(verifier.salt)) {
			return passwordVerifier{}, errors.New("invalid PBKDF2 verifier")
		}
		rounds, err := strconv.Atoi(fields[1])
		if err != nil || (rounds != passwordRounds && rounds != consoleRounds) {
			return passwordVerifier{}, errors.New("unsupported PBKDF2 rounds")
		}
		verifier.rounds = rounds
		if _, err := hex.Decode(verifier.salt[:], []byte(fields[2])); err != nil {
			return passwordVerifier{}, errors.New("invalid password verifier salt")
		}
		hashText = fields[3]
	case randomFormat:
		if len(fields) != 2 {
			return passwordVerifier{}, errors.New("invalid generated password verifier")
		}
		hashText = fields[1]
	default:
		return passwordVerifier{}, errors.New("unknown password verifier format")
	}
	if len(hashText) != hex.EncodedLen(len(verifier.hash)) {
		return passwordVerifier{}, errors.New("invalid password verifier digest size")
	}
	if _, err := hex.Decode(verifier.hash[:], []byte(hashText)); err != nil {
		return passwordVerifier{}, errors.New("invalid password verifier hash")
	}
	return verifier, nil
}

func (p passwordVerifier) matches(username, password string) bool {
	return p.matchesAccount(adminName, username, password)
}

func (p passwordVerifier) matchesAccount(expectedName, username, password string) bool {
	correctName := subtle.ConstantTimeCompare([]byte(username), []byte(expectedName))
	switch p.format {
	case pbkdf2Format:
		// Older passwords used a byte minimum and may contain fewer than eight runes.
		const minStoredPasswordBytes = 8
		if len(password) < minStoredPasswordBytes || len(password) > maxPasswordBytes {
			return false
		}
		digest, err := derivePassword(password, p.salt[:], p.rounds)
		return err == nil && correctName&subtle.ConstantTimeCompare(digest, p.hash[:]) == 1
	case randomFormat:
		if len(password) != base64.RawURLEncoding.EncodedLen(randomBytes) {
			return false
		}
		var decoded [randomBytes]byte
		if length, err := base64.RawURLEncoding.Strict().Decode(decoded[:], []byte(password)); err != nil || length != len(decoded) {
			return false
		}
		digest := sha256.Sum256([]byte(password))
		return correctName&subtle.ConstantTimeCompare(digest[:], p.hash[:]) == 1
	default:
		return false
	}
}

type loginAttempts struct {
	count   int
	expires time.Time
}

type authState struct {
	admin    adminCredential
	verify   chan struct{}
	mu       sync.Mutex
	sessions map[string]time.Time
	sources  map[netip.Addr]int
	total    loginAttempts
}

func newAuth(verifier passwordVerifier) *authState {
	return newAuthState(adminCredential{Name: adminName, verifier: verifier})
}

func newAuthState(admin adminCredential) *authState {
	return &authState{
		admin:    admin,
		verify:   make(chan struct{}, 1),
		sessions: make(map[string]time.Time, maxSessions),
		sources:  make(map[netip.Addr]int, maxTotalLogins),
	}
}

func (a *authState) currentAdmin() adminCredential {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.admin
}

func (a *authState) replaceAdmin(admin adminCredential) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.admin = admin
	clear(a.sessions)
}

func attemptAddress(remoteAddr string) netip.Addr {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return ip.Unmap()
}

func (a *authState) allowAttempt(remoteAddr string, now time.Time) bool {
	ip := attemptAddress(remoteAddr)
	if !ip.IsValid() {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.total.expires.After(now) {
		a.total = loginAttempts{expires: now.Add(loginWindow)}
		clear(a.sources)
	}
	if a.total.count >= maxTotalLogins || a.sources[ip] >= maxSourceLogins {
		return false
	}
	a.sources[ip]++
	a.total.count++
	return true
}

// Called after a successful password check while the caller holds verify.
func (a *authState) releaseAttempt(remoteAddr string) {
	ip := attemptAddress(remoteAddr)
	a.mu.Lock()
	defer a.mu.Unlock()
	if count := a.sources[ip]; count > 0 {
		a.total.count--
		if count == 1 {
			delete(a.sources, ip)
		} else {
			a.sources[ip]--
		}
	}
}

func (a *authState) beginSession(w http.ResponseWriter, now time.Time) error {
	_, err := a.issueSession(w, now)
	return err
}

func (a *authState) issueSession(w http.ResponseWriter, now time.Time) (string, error) {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	value := base64.RawURLEncoding.EncodeToString(token[:])
	expires := now.Add(sessionLifetime)
	a.mu.Lock()
	var oldestToken string
	var oldestExpiry time.Time
	for existing, until := range a.sessions {
		if !until.After(now) {
			delete(a.sessions, existing)
		} else if oldestToken == "" || until.Before(oldestExpiry) {
			oldestToken, oldestExpiry = existing, until
		}
	}
	if len(a.sessions) >= maxSessions {
		delete(a.sessions, oldestToken)
	}
	a.sessions[value] = expires
	a.mu.Unlock()
	http.SetCookie(w, authCookie(value, expires, int(sessionLifetime.Seconds())))
	return value, nil
}

func (a *authState) activeSession(r *http.Request, now time.Time) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || len(cookie.Value) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	expires, exists := a.sessions[cookie.Value]
	if !expires.After(now) {
		delete(a.sessions, cookie.Value)
		return false
	}
	return exists
}

func (a *authState) endSession(w http.ResponseWriter, r *http.Request) bool {
	active := false
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		a.mu.Lock()
		active = a.sessions[cookie.Value].After(time.Now())
		delete(a.sessions, cookie.Value)
		a.mu.Unlock()
	}
	http.SetCookie(w, authCookie("", time.Unix(1, 0), -1))
	return active
}

func authCookie(value string, expires time.Time, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     sessionCookie,
		Value:    value,
		Path:     "/",
		Expires:  expires,
		MaxAge:   maxAge,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
}
