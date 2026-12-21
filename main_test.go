package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func newTestProxy(t *testing.T, discordHandler http.Handler, guilds []string) *httptest.Server {
	t.Helper()
	discord := httptest.NewServer(discordHandler)
	t.Cleanup(discord.Close)

	guildMap := make(map[string]struct{}, len(guilds))
	for _, id := range guilds {
		guildMap[id] = struct{}{}
	}

	p := &proxy{
		discordBase: discord.URL,
		httpClient:  discord.Client(),
		guilds:      guildMap,
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	srv := httptest.NewServer(p.routes())
	t.Cleanup(srv.Close)
	return srv
}

func TestUserinfoGuildsAndRoles(t *testing.T) {
	discord := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/users/@me":
			_, _ = io.WriteString(w, `{"id":"42","username":"vikings","global_name":"Odin","avatar":"a_deadbeef","email":"odin@example.com","verified":true}`)
		case "/users/@me/guilds":
			_, _ = io.WriteString(w, `[{"id":"100"},{"id":"200"}]`)
		case "/users/@me/guilds/100/member":
			_, _ = io.WriteString(w, `{"roles":["900","901"]}`)
		default:
			http.NotFound(w, r)
		}
	})

	srv := newTestProxy(t, discord, []string{"100", "300"})

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			req, _ := http.NewRequest(method, srv.URL+"/userinfo", nil)
			req.Header.Set("Authorization", "Bearer tok-123")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if got := resp.Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}

			var got userinfoResponse
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			want := userinfoResponse{
				Sub:               "42",
				PreferredUsername: "vikings",
				Name:              "Odin",
				Email:             "odin@example.com",
				EmailVerified:     true,
				Picture:           "https://cdn.discordapp.com/avatars/42/a_deadbeef.png",
				Groups:            []string{"guild:100", "role:100:900", "role:100:901"},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestUserinfoNameFallback(t *testing.T) {
	discord := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/@me":
			_, _ = io.WriteString(w, `{"id":"7","username":"alice","global_name":"","avatar":null,"email":"alice@example.com","verified":true}`)
		case "/users/@me/guilds":
			_, _ = io.WriteString(w, `[{"id":"20"},{"id":"10"}]`)
		case "/users/@me/guilds/10/member", "/users/@me/guilds/20/member":
			_, _ = io.WriteString(w, `{"roles":[]}`)
		default:
			http.NotFound(w, r)
		}
	})

	srv := newTestProxy(t, discord, []string{"10", "20"})
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/userinfo", nil)
	req.Header.Set("Authorization", "bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var raw map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["picture"]; ok {
		t.Errorf("picture claim present for null avatar: %v", raw["picture"])
	}
	if raw["name"] != "alice" {
		t.Errorf("name = %q, want alice", raw["name"])
	}
	wantGroups := []any{"guild:10", "guild:20"}
	if !reflect.DeepEqual(raw["groups"], wantGroups) {
		t.Errorf("groups = %v, want %v", raw["groups"], wantGroups)
	}
}

func TestUserinfoRejections(t *testing.T) {
	tests := []struct {
		name        string
		authHeader  string
		guilds      []string
		discord     http.HandlerFunc
		wantStatus  int
		wantWWWAuth string
	}{
		{
			name:        "missing auth header",
			authHeader:  "",
			discord:     func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
			wantStatus:  http.StatusUnauthorized,
			wantWWWAuth: "Bearer",
		},
		{
			name:        "malformed auth header",
			authHeader:  "Basic abc",
			discord:     func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
			wantStatus:  http.StatusUnauthorized,
			wantWWWAuth: `Bearer error="invalid_token"`,
		},
		{
			name:       "not in configured guilds",
			authHeader: "Bearer tok",
			guilds:     []string{"999"},
			discord: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/users/@me":
					_, _ = io.WriteString(w, `{"id":"1","username":"bob","email":"bob@example.com","verified":true}`)
				case "/users/@me/guilds":
					_, _ = io.WriteString(w, `[{"id":"111"}]`)
				default:
					t.Errorf("unexpected discord request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "unverified email",
			authHeader: "Bearer tok",
			discord: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/users/@me":
					_, _ = io.WriteString(w, `{"id":"1","username":"bob","email":"bob@example.com","verified":false}`)
				case "/users/@me/guilds":
					_, _ = io.WriteString(w, `[]`)
				}
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "discord 401 token rejected",
			authHeader: "Bearer expired",
			discord: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			},
			wantStatus:  http.StatusUnauthorized,
			wantWWWAuth: `Bearer error="invalid_token"`,
		},
		{
			name:       "missing member scope returns 502",
			authHeader: "Bearer tok",
			guilds:     []string{"100"},
			discord: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/users/@me":
					_, _ = io.WriteString(w, `{"id":"1","username":"bob","email":"bob@example.com","verified":true}`)
				case "/users/@me/guilds":
					_, _ = io.WriteString(w, `[{"id":"100"}]`)
				case "/users/@me/guilds/100/member":
					http.Error(w, "missing scope", http.StatusForbidden)
				}
			},
			wantStatus: http.StatusBadGateway,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestProxy(t, tc.discord, tc.guilds)
			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/userinfo", nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if got := resp.Header.Get("WWW-Authenticate"); got != tc.wantWWWAuth {
				t.Errorf("WWW-Authenticate = %q, want %q", got, tc.wantWWWAuth)
			}
		})
	}
}

func TestLoadConfigValidation(t *testing.T) {
	env := map[string]string{
		"GUILDS": "123, 456, 123",
	}
	cfg, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.listenAddr != defaultListenAddr {
		t.Errorf("listenAddr = %q, want %q", cfg.listenAddr, defaultListenAddr)
	}
	if len(cfg.guilds) != 2 {
		t.Errorf("guilds = %v, want 2 entries", cfg.guilds)
	}

	invalidEnvs := []struct {
		name string
		env  map[string]string
	}{
		{name: "missing GUILDS", env: map[string]string{}},
		{name: "empty GUILDS", env: map[string]string{"GUILDS": " , "}},
		{name: "non-numeric snowflake", env: map[string]string{"GUILDS": "../bad"}},
	}
	for _, tc := range invalidEnvs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadConfig(func(k string) string { return tc.env[k] }); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}
