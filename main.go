package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultListenAddr  = "127.0.0.1:8080"
	defaultDiscordBase = "https://discord.com/api/v10"
	discordCDNBase     = "https://cdn.discordapp.com"
	maxResponseBytes   = 4 << 20
	userAgent          = "discoid/1.0"
)

type config struct {
	listenAddr string
	guilds     map[string]struct{}
}

type proxy struct {
	discordBase string
	httpClient  *http.Client
	guilds      map[string]struct{}
	logger      *slog.Logger
}

type discordUser struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	GlobalName string `json:"global_name"`
	Avatar     string `json:"avatar"`
	Email      string `json:"email"`
	Verified   bool   `json:"verified"`
}

type discordGuild struct {
	ID string `json:"id"`
}

type discordMember struct {
	Roles []string `json:"roles"`
}

type userinfoResponse struct {
	Sub               string   `json:"sub"`
	PreferredUsername string   `json:"preferred_username"`
	Name              string   `json:"name"`
	Email             string   `json:"email"`
	EmailVerified     bool     `json:"email_verified"`
	Picture           string   `json:"picture,omitempty"`
	Groups            []string `json:"groups"`
}

type upstreamError struct {
	status   int
	endpoint string
}

func (e *upstreamError) Error() string {
	return fmt.Sprintf("discord %s returned status %d", e.endpoint, e.status)
}

func loadConfig(getenv func(string) string) (config, error) {
	listenAddr := strings.TrimSpace(getenv("LISTEN_ADDR"))
	if listenAddr == "" {
		listenAddr = defaultListenAddr
	}

	guildList, err := parseSnowflakes(getenv("GUILDS"))
	if err != nil {
		return config{}, fmt.Errorf("GUILDS: %w", err)
	}
	if len(guildList) == 0 {
		return config{}, errors.New("GUILDS is required")
	}
	guilds := make(map[string]struct{}, len(guildList))
	for _, id := range guildList {
		guilds[id] = struct{}{}
	}

	return config{
		listenAddr: listenAddr,
		guilds:     guilds,
	}, nil
}

func parseSnowflakes(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []string
	seen := make(map[string]struct{})
	for part := range strings.SplitSeq(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		if !isDigits(id) {
			return nil, fmt.Errorf("invalid snowflake %q", id)
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func bearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	return token, true
}

func (p *proxy) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /userinfo", p.handleUserinfo)
	mux.HandleFunc("POST /userinfo", p.handleUserinfo)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

func (p *proxy) handleUserinfo(w http.ResponseWriter, r *http.Request) {
	authHeader := r.Header.Get("Authorization")
	token, ok := bearerToken(authHeader)
	if !ok {
		if strings.TrimSpace(authHeader) == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
		} else {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		}
		http.Error(w, "missing or invalid bearer token", http.StatusUnauthorized)
		return
	}

	var (
		user     discordUser
		guilds   []discordGuild
		userErr  error
		guildErr error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		userErr = p.discordGet(r.Context(), token, "/users/@me", &user)
	}()
	go func() {
		defer wg.Done()
		guildErr = p.discordGet(r.Context(), token, "/users/@me/guilds?limit=200", &guilds)
	}()
	wg.Wait()

	if err := errors.Join(userErr, guildErr); err != nil {
		p.writeUpstreamError(w, userErr, guildErr)
		return
	}

	if user.ID == "" {
		p.logger.Error("discord /users/@me returned empty user id")
		http.Error(w, "invalid discord user response", http.StatusBadGateway)
		return
	}
	// Reject unverified emails so downstream OIDC clients cannot rely on unverified addresses.
	if user.Email == "" || !user.Verified {
		p.logger.Warn("rejecting discord user without verified email", "user_id", user.ID)
		http.Error(w, "verified email required", http.StatusForbidden)
		return
	}

	matchedGuilds := make(map[string]struct{}, len(p.guilds))
	for _, g := range guilds {
		if _, ok := p.guilds[g.ID]; ok {
			matchedGuilds[g.ID] = struct{}{}
		}
	}
	if len(matchedGuilds) == 0 {
		p.logger.Info("rejecting discord user outside configured guilds", "user_id", user.ID)
		http.Error(w, "guild membership required", http.StatusForbidden)
		return
	}

	groups := make([]string, 0, len(matchedGuilds))
	roleTargets := make([]string, 0, len(matchedGuilds))
	for id := range matchedGuilds {
		groups = append(groups, "guild:"+id)
		roleTargets = append(roleTargets, id)
	}

	roles, err := p.fetchRoles(r.Context(), token, roleTargets)
	if err != nil {
		p.writeUpstreamError(w, err)
		return
	}
	groups = append(groups, roles...)

	slices.Sort(groups)

	name := user.GlobalName
	if name == "" {
		name = user.Username
	}

	var picture string
	if user.Avatar != "" {
		picture = discordCDNBase + "/avatars/" + url.PathEscape(user.ID) + "/" + url.PathEscape(user.Avatar) + ".png"
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(userinfoResponse{
		Sub:               user.ID,
		PreferredUsername: user.Username,
		Name:              name,
		Email:             user.Email,
		EmailVerified:     true,
		Picture:           picture,
		Groups:            groups,
	}); err != nil {
		p.logger.Error("failed to encode userinfo response", "err", err)
	}
}

func (p *proxy) fetchRoles(ctx context.Context, token string, guildIDs []string) ([]string, error) {
	type result struct {
		guildID string
		roles   []string
		err     error
	}

	results := make([]result, len(guildIDs))
	var wg sync.WaitGroup
	for i, guildID := range guildIDs {
		wg.Add(1)
		go func(i int, guildID string) {
			defer wg.Done()
			var member discordMember
			err := p.discordGet(ctx, token, "/users/@me/guilds/"+guildID+"/member", &member)
			if err != nil {
				var ue *upstreamError
				if errors.As(err, &ue) && ue.status == http.StatusNotFound {
					return
				}
				results[i].err = err
				return
			}
			results[i] = result{guildID: guildID, roles: member.Roles}
		}(i, guildID)
	}
	wg.Wait()

	var groups []string
	for _, res := range results {
		if res.err != nil {
			return nil, res.err
		}
		for _, roleID := range res.roles {
			if roleID != "" {
				groups = append(groups, "role:"+res.guildID+":"+roleID)
			}
		}
	}
	return groups, nil
}

func (p *proxy) discordGet(ctx context.Context, token, endpoint string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.discordBase+endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("discord %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return &upstreamError{status: resp.StatusCode, endpoint: endpoint}
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(dst); err != nil {
		return fmt.Errorf("decode discord %s: %w", endpoint, err)
	}
	return nil
}

func (p *proxy) writeUpstreamError(w http.ResponseWriter, errs ...error) {
	for _, err := range errs {
		if err == nil {
			continue
		}
		var ue *upstreamError
		if errors.As(err, &ue) {
			switch ue.status {
			case http.StatusUnauthorized:
				p.logger.Warn("discord rejected bearer token", "endpoint", ue.endpoint)
				w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
				http.Error(w, "invalid discord token", http.StatusUnauthorized)
				return
			case http.StatusTooManyRequests:
				p.logger.Warn("discord rate limited request", "endpoint", ue.endpoint)
				http.Error(w, "discord rate limited", http.StatusServiceUnavailable)
				return
			case http.StatusForbidden:
				p.logger.Error("discord returned 403; verify OAuth scopes (identify email guilds guilds.members.read)", "endpoint", ue.endpoint)
				http.Error(w, "discord upstream error", http.StatusBadGateway)
				return
			}
		}
		p.logger.Error("discord request failed", "err", err)
	}
	http.Error(w, "discord upstream error", http.StatusBadGateway)
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		logger.Error("invalid configuration", "err", err)
		os.Exit(1)
	}

	p := &proxy{
		discordBase: defaultDiscordBase,
		httpClient:  &http.Client{Timeout: 10 * time.Second},
		guilds:      cfg.guilds,
		logger:      logger,
	}

	srv := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           p.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      25 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening",
			"addr", cfg.listenAddr,
			"guilds", len(cfg.guilds),
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			logger.Error("server exited", "err", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "err", err)
			os.Exit(1)
		}
	}
}
