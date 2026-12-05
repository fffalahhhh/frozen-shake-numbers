package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	sessionCookie = "fs_session"
	sessionTTL    = 30 * 24 * time.Hour
)

type user struct {
	ID            string  `json:"id"`
	Phone         string  `json:"phone"`
	Name          string  `json:"name"`
	DefaultShopID *string `json:"defaultShopId"`
}

type ctxKey struct{}

func currentUser(r *http.Request) *user { return r.Context().Value(ctxKey{}).(*user) }

// newToken returns a random URL-safe token and the SHA-256 hash we store.
// Only hashes hit the database, so a DB leak doesn't leak live sessions.
func newToken() (string, []byte) {
	b := make([]byte, 32)
	rand.Read(b)
	tok := base64.RawURLEncoding.EncodeToString(b)
	return tok, hashToken(tok)
}

func hashToken(tok string) []byte {
	s := sha256.Sum256([]byte(tok))
	return s[:]
}

// authed wraps a handler that requires a signed-in user.
func (a *app) authed(fn func(http.ResponseWriter, *http.Request) error) http.Handler {
	return h(func(w http.ResponseWriter, r *http.Request) error {
		c, err := r.Cookie(sessionCookie)
		if err != nil {
			return errUnauthorized
		}
		u := &user{}
		err = a.db.QueryRow(r.Context(), `
			SELECT u.id, u.phone, u.name, u.default_shop_id
			FROM sessions s JOIN users u ON u.id = s.user_id
			WHERE s.token_hash = $1 AND s.expires_at > now() AND u.phone IS NOT NULL`, hashToken(c.Value)).
			Scan(&u.ID, &u.Phone, &u.Name, &u.DefaultShopID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errUnauthorized
		} else if err != nil {
			return err
		}
		return fn(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
	})
}

func (a *app) startSession(ctx context.Context, w http.ResponseWriter, userID string) error {
	tok, hash := newToken()
	if _, err := a.db.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		hash, userID, time.Now().Add(sessionTTL)); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: tok, Path: "/api", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: a.cfg.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
	return nil
}

var errNotRegistered = &apiError{http.StatusNotFound, "not_registered", "This number isn't registered. Ask the admin to add it."}

// phoneCheck runs before the app asks Firebase for an SMS, so we don't pay for
// codes that can never sign in. The real allowlist check is in firebaseLogin.
// TODO: rate limit per client once we know which header carries the real IP on
// Render (the last X-Forwarded-For entry is a shared, rotating proxy address there).
func (a *app) phoneCheck(w http.ResponseWriter, r *http.Request) error {
	var in struct{ Phone string }
	if err := decode(w, r, &in); err != nil {
		return err
	}
	var ok bool
	if err := a.db.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM users WHERE phone = $1)`, in.Phone).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errNotRegistered
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// limiter allows a few calls per key per minute and per hour.
// ponytail: in memory, per process; move it to the database if the API ever runs on more than one instance.
type limiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

const (
	perMinute = 5
	perHour   = 20
)

func (l *limiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hits == nil {
		l.hits = map[string][]time.Time{}
	}
	if len(l.hits) > 10000 { // forget idle clients so the map can't grow forever
		for k, v := range l.hits {
			if len(v) == 0 || now.Sub(v[len(v)-1]) >= time.Hour {
				delete(l.hits, k)
			}
		}
	}
	var hour []time.Time
	minute := 0
	for _, t := range l.hits[key] {
		if now.Sub(t) < time.Hour {
			hour = append(hour, t)
			if now.Sub(t) < time.Minute {
				minute++
			}
		}
	}
	ok := minute < perMinute && len(hour) < perHour
	if ok {
		hour = append(hour, now)
	}
	l.hits[key] = hour
	return ok
}

// clientIP is the caller's address as seen by the nearest proxy: the last
// X-Forwarded-For entry (Render appends the caller's IP; on the VPS, Caddy sets
// it and nginx passes it through), else the TCP peer. Earlier entries come from
// the client and can be forged, so they're ignored.
func clientIP(r *http.Request) string {
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		last := xff[len(xff)-1]
		if i := strings.LastIndex(last, ","); i >= 0 {
			last = last[i+1:]
		}
		if ip := strings.TrimSpace(last); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// debugIP shows the caller's own forwarding headers, to find which one holds
// the real client IP behind Render's proxy. Temporary: remove with the fix.
func debugIP(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, http.StatusOK, map[string]any{
		"remoteAddr":     r.RemoteAddr,
		"xForwardedFor":  r.Header.Values("X-Forwarded-For"),
		"cfConnectingIp": r.Header.Get("CF-Connecting-IP"),
		"trueClientIp":   r.Header.Get("True-Client-IP"),
		"xRealIp":        r.Header.Get("X-Real-IP"),
		"forwarded":      r.Header.Get("Forwarded"),
		"cfRay":          r.Header.Get("CF-Ray"),
	})
}

// firebaseLogin exchanges a Firebase phone-auth ID token for our own session.
func (a *app) firebaseLogin(w http.ResponseWriter, r *http.Request) error {
	var in struct{ IDToken string }
	if err := decode(w, r, &in); err != nil {
		return err
	}
	phone, err := a.verifyFirebaseToken(r.Context(), in.IDToken)
	if err != nil {
		return &apiError{http.StatusUnauthorized, "invalid_token", "Verification failed. Please try again."}
	}
	var id string
	err = a.db.QueryRow(r.Context(), `SELECT id FROM users WHERE phone = $1`, phone).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotRegistered // a real number, but not one the admin added
	} else if err != nil {
		return err
	}
	a.db.Exec(r.Context(), `DELETE FROM sessions WHERE expires_at < now()`)
	if err := a.startSession(r.Context(), w, id); err != nil {
		return err
	}
	return a.writeMe(w, r, id, http.StatusOK)
}

func (a *app) logout(w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if _, err := a.db.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash = $1`, hashToken(c.Value)); err != nil {
			return err
		}
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/api", MaxAge: -1,
		HttpOnly: true, Secure: a.cfg.CookieSecure, SameSite: http.SameSiteLaxMode})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (a *app) me(w http.ResponseWriter, r *http.Request) error {
	return a.writeMe(w, r, currentUser(r).ID, http.StatusOK)
}

func (a *app) writeMe(w http.ResponseWriter, r *http.Request, id string, status int) error {
	u := user{}
	if err := a.db.QueryRow(r.Context(), `SELECT id, phone, name, default_shop_id FROM users WHERE id = $1`, id).
		Scan(&u.ID, &u.Phone, &u.Name, &u.DefaultShopID); err != nil {
		return err
	}
	return writeJSON(w, status, map[string]any{"user": u})
}

// Firebase ID tokens are RS256 JWTs signed with Google's rotating keys:
// https://firebase.google.com/docs/auth/admin/verify-id-tokens#verify_id_tokens_using_a_third-party_jwt_library
const firebaseCertsURL = "https://www.googleapis.com/robot/v1/metadata/x509/securetoken@system.gserviceaccount.com"

var (
	fbMu      sync.Mutex
	fbCache   map[string]*rsa.PublicKey
	fbExpires time.Time
)

// firebaseKeys returns Google's token-signing keys, cached for the max-age
// Google sends.
func firebaseKeys(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	fbMu.Lock()
	defer fbMu.Unlock()
	if time.Now().Before(fbExpires) {
		return fbCache, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, firebaseCertsURL, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("firebase certs: %s", res.Status)
	}
	var pems map[string]string
	if err := json.NewDecoder(res.Body).Decode(&pems); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for kid, p := range pems {
		if b, _ := pem.Decode([]byte(p)); b != nil {
			if c, err := x509.ParseCertificate(b.Bytes); err == nil {
				if k, ok := c.PublicKey.(*rsa.PublicKey); ok {
					keys[kid] = k
				}
			}
		}
	}
	maxAge := time.Hour
	if _, v, ok := strings.Cut(res.Header.Get("Cache-Control"), "max-age="); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(strings.Split(v, ",")[0])); err == nil {
			maxAge = time.Duration(n) * time.Second
		}
	}
	fbCache, fbExpires = keys, time.Now().Add(maxAge)
	return keys, nil
}

// verifyFirebaseToken checks a Firebase ID token and returns its verified
// E.164 phone number.
func (a *app) verifyFirebaseToken(ctx context.Context, tok string) (string, error) {
	bad := errors.New("invalid firebase token")
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", bad
	}
	var hdr struct{ Alg, Kid string }
	var c struct {
		Aud, Iss, Sub string
		Exp, Iat      int64
		AuthTime      int64  `json:"auth_time"`
		Phone         string `json:"phone_number"`
		Firebase      struct {
			Provider string `json:"sign_in_provider"`
		}
	}
	if jwtPart(parts[0], &hdr) != nil || jwtPart(parts[1], &c) != nil || hdr.Alg != "RS256" {
		return "", bad
	}
	keysFn := a.fbKeys
	if keysFn == nil {
		keysFn = firebaseKeys
	}
	keys, err := keysFn(ctx)
	if err != nil {
		return "", err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	key := keys[hdr.Kid]
	if key == nil || err != nil {
		return "", bad
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		return "", bad
	}
	now, p := time.Now().Unix(), a.cfg.FirebaseProject
	if p == "" || c.Aud != p || c.Iss != "https://securetoken.google.com/"+p || c.Sub == "" ||
		c.Exp <= now || c.Iat > now+60 || c.AuthTime > now+60 ||
		now-c.AuthTime > 300 || // the code must have been entered in the last 5 minutes
		c.Firebase.Provider != "phone" || c.Phone == "" {
		return "", bad
	}
	return c.Phone, nil
}

func jwtPart(s string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
