//go:build component

package component

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

const reviewUsersRef = "da32a0c01ee04ac02ea46564daabd8a63ba3c7e2"

type liveReviewActor struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

type liveReviewUsers struct {
	URL       string
	ReadToken string
	Admin     liveReviewActor
	client    *http.Client
}

func startReviewUsers(t *testing.T, pool *pgxpool.Pool, topic string) liveReviewUsers {
	t.Helper()
	binary, migrations := os.Getenv("REVIEW_TEST_USERS_BINARY"), os.Getenv("REVIEW_TEST_USERS_MIGRATIONS")
	if binary == "" || migrations == "" {
		if os.Getenv("REVIEW_TEST_USERS_REQUIRED") == "true" {
			t.Fatal("Users fixture binary and migrations are required")
		}
		t.Skip("build the pinned Users fixture to run the live review integration")
	}
	info, err := buildinfo.ReadFile(binary)
	if err != nil {
		t.Fatal("cannot read Users fixture build information")
	}
	var ref, modified string
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" {
			ref = setting.Value
		}
		if setting.Key == "vcs.modified" {
			modified = setting.Value
		}
	}
	if ref != reviewUsersRef || modified != "false" {
		t.Fatal("Users fixture does not match the pinned clean source")
	}
	schema := "review_users_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, createErr := pool.Exec(t.Context(), "CREATE SCHEMA "+quoted); createErr != nil {
		t.Fatal(createErr)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, cleanupErr := pool.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE"); cleanupErr != nil {
			t.Error("clean up owned Users schema", cleanupErr)
		}
	})
	database, err := url.Parse(os.Getenv("COMPONENT_TEST_DSN"))
	if err != nil || (database.Scheme != "postgres" && database.Scheme != "postgresql") {
		t.Fatal("live fixture requires a PostgreSQL URL")
	}
	if database.User != nil {
		database.User = url.User(database.User.Username())
	}
	query := database.Query()
	query.Del("password")
	// Расширения Content лежат в public; таблицы Users остаются в собственной схеме.
	query.Set("search_path", schema+",public")
	database.RawQuery = query.Encode()
	initializeReviewVersionTable(t, pool, schema, migrations)
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ready":
			w.WriteHeader(http.StatusOK)
		case "/v1/topics/" + topic:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":%q,"status":"active"}`, topic)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(catalog.Close)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if closeErr := listener.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	readToken, password := "fixture-"+uuid.NewString(), "Fixture-"+uuid.NewString()+"Aa1!"
	email := "review-admin-" + uuid.NewString() + "@example.test"
	env := []string{
		"PATH=" + os.Getenv("PATH"), "ENV=test", "SERVICE_NAME=review-users-fixture", "HTTP_ADDR=" + address,
		"DATABASE_URL=" + database.String(), "PGPASSWORD=" + pool.Config().ConnConfig.Password,
		"USERS_PROFILE=local", "JWT_SECRET=fixture-" + uuid.NewString(),
		"USERS_ENTITIES_URL=" + catalog.URL, "USERS_REVIEW_GRANTS_TOKEN=" + readToken,
		"MEDIA_URL=" + catalog.URL, "MEDIA_USERS_TOKEN=fixture-" + uuid.NewString(),
		"BOOTSTRAP_SUPERUSER_EMAIL=" + email, "BOOTSTRAP_SUPERUSER_PASSWORD=" + password,
		"BOOTSTRAP_SUPERUSER_USERNAME=reviewadmin" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
		"LOGIN_IP_MAX_ATTEMPTS=1000",
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	migrate := exec.CommandContext(ctx, binary, "migrate", "--dir", migrations, "--dsn", database.String(), "up") //nolint:gosec // Только тестовая сборка Users с проверенным commit.
	migrate.Env, migrate.Dir, migrate.Stdout, migrate.Stderr = env, t.TempDir(), io.Discard, io.Discard
	err = migrate.Run()
	cancel()
	if err != nil {
		t.Fatal("Users fixture migration failed", err)
	}
	processContext, stop := context.WithCancel(t.Context())
	command := exec.CommandContext(processContext, binary, "serve") //nolint:gosec // Тот же проверенный бинарник, без shell и наследования секретов.
	command.Env, command.Dir, command.Stdout, command.Stderr = env, t.TempDir(), io.Discard, io.Discard
	if err := command.Start(); err != nil {
		stop()
		t.Fatal("Users fixture start failed")
	}
	done := make(chan struct{})
	go func() { _ = command.Wait(); close(done) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Users fixture did not stop")
		}
	})
	fixture := liveReviewUsers{
		URL:       "http://" + address,
		ReadToken: readToken,
		client: &http.Client{
			Timeout: 5 * time.Second,
		},
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		response, requestErr := fixture.client.Get(fixture.URL + "/health")
		if requestErr == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("Users fixture did not become healthy")
		}
		time.Sleep(50 * time.Millisecond)
	}
	fixture.Admin = fixture.authenticate(t, "login", map[string]any{"email": email, "password": password})

	return fixture
}

func initializeReviewVersionTable(t *testing.T, pool *pgxpool.Pool, schema, migrations string) {
	t.Helper()
	config := pool.Config().ConnConfig.Copy()
	// Сначала отдельная таблица версий, иначе search_path найдет goose_db_version Content.
	config.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*config)
	defer func() { _ = db.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS(migrations))
	if err != nil {
		t.Fatal("initialize Users version table", err)
	}
	if _, err = provider.GetDBVersion(t.Context()); err != nil {
		t.Fatal("initialize Users version table", err)
	}
}

func (u liveReviewUsers) authenticate(t *testing.T, operation string, input map[string]any) liveReviewActor {
	t.Helper()
	type payload struct {
		Token string `json:"token"`
		User  struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	query := "mutation Auth($input:" + strings.ToUpper(operation[:1]) + operation[1:] + "Input!){" + operation + "(input:$input){token user{id}}}"
	body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"input": input}})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, u.URL+"/query", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := u.client.Do(request)
	if err != nil {
		t.Fatal("Users authentication unavailable")
	}
	defer func() { _ = response.Body.Close() }()
	var result struct {
		Data   map[string]payload `json:"data"`
		Errors []json.RawMessage  `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(&result); err != nil || response.StatusCode != http.StatusOK || len(result.Errors) > 0 {
		t.Fatal("Users authentication failed")
	}
	auth := result.Data[operation]
	if uuid.Validate(auth.User.ID) != nil || auth.Token == "" {
		t.Fatal("Users authentication returned incomplete identity")
	}

	return liveReviewActor{
		ID:    auth.User.ID,
		Token: auth.Token,
	}
}

func (u liveReviewUsers) register(t *testing.T) liveReviewActor {
	t.Helper()
	id := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]

	return u.authenticate(t, "register", map[string]any{
		"email": "review-" + id + "@example.test", "password": "Fixture-" + uuid.NewString() + "Aa1!", "username": "review" + id,
	})
}

func (u liveReviewUsers) grant(t *testing.T, topic, user string, enabled bool) {
	t.Helper()
	method, reason := http.MethodDelete, "assignment_ended"
	if enabled {
		method, reason = http.MethodPut, "qualification_verified"
	}
	body, err := json.Marshal(map[string]string{"reason": reason})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), method, u.URL+"/internal/review-grants/"+topic+"/"+user, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+u.Admin.Token)
	request.Header.Set("Content-Type", "application/json")
	response, err := u.client.Do(request)
	if err != nil {
		t.Fatal("Users grant operation unavailable")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusNoContent {
		t.Fatal("Users rejected the grant operation", strconv.Itoa(response.StatusCode))
	}
}
