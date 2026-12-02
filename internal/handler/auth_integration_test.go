package handler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Promise111/url-shortener-go-gin/internal/config"
	"github.com/Promise111/url-shortener-go-gin/internal/database"
	"github.com/Promise111/url-shortener-go-gin/internal/handler"
	"github.com/Promise111/url-shortener-go-gin/internal/queue"
	"github.com/Promise111/url-shortener-go-gin/internal/repository"
	"github.com/Promise111/url-shortener-go-gin/internal/router"
	"github.com/Promise111/url-shortener-go-gin/internal/token"
	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
)

type testApp struct {
	cfg   *config.Config
	pool  *pgxpool.Pool
	asynq *asynq.Client
	rds   *redis.Client
	r     *gin.Engine
}

func setupTestApp(t *testing.T) *testApp {
	t.Helper()

	gin.SetMode(gin.TestMode)

	godotenv.Load("../../.env")
	cfg := config.Load()

	if cfg.TestDatabaseURL == "" || cfg.TestRedisURL == "" {
		t.Skip("Test DB or redis URLs not set")
	}

	pool, err := database.Connect(cfg.TestDatabaseURL)
	if err != nil {
		t.Skipf("Database unavailable %v", err)
	}

	rds, err := database.ConnectRedis(cfg.TestRedisURL)
	if err != nil {
		t.Skipf("Redis connection failed %v", err)
	}

	asynqClient := queue.NewClient(cfg.TestRedisURL)

	r := router.Router(pool, cfg, rds, asynqClient)

	t.Cleanup(func() {
		asynqClient.Close()
		rds.Close()
		pool.Close()
	})
	return &testApp{asynq: asynqClient, cfg: cfg, pool: pool, rds: rds, r: r}
}

func doJSON(r *gin.Engine, method string, path string, body io.Reader, accessToken string) *httptest.ResponseRecorder {
	var req = httptest.NewRequest(method, path, body)
	req.Header.Set("Content-Type", "application/json")
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	var writer = httptest.NewRecorder()
	r.ServeHTTP(writer, req)
	return writer
}

func generateRandomEmail() string {
	return fmt.Sprintf("u-%d@test.local", time.Now().UnixNano())
}

func generateRandomUsername() string {
	return fmt.Sprintf("user%d", time.Now().UnixNano())
}

func registerVerifiedUser(t *testing.T, app *testApp, password string) string {
	t.Helper()

	registerURLPath := "/api/v1/auth/register"
	loginURLPath := "/api/v1/auth/login"
	verifyURLPath := "/api/v1/auth/verify-email?token=%s"

	email := generateRandomEmail()
	userOneUsername := generateRandomUsername()
	var registerResp handler.CreateUserResponse
	var loginResp handler.LoginResponse
	var err error
	var ctx context.Context = t.Context()

	registerBodyString := fmt.Sprintf(`{"email":"%s","password":"%s","username":"%s"}`, email, password, userOneUsername)
	registerBody := strings.NewReader(registerBodyString)
	registerWriter := doJSON(app.r, http.MethodPost, registerURLPath, registerBody, "")

	if registerWriter.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", registerWriter.Code, registerWriter.Body.String())
	}

	if err = json.Unmarshal(registerWriter.Body.Bytes(), &registerResp); err != nil {
		t.Fatalf("decode register body: %v; raw=%s", err, registerWriter.Body.String())
	}

	if err = repository.DeleteEmailVerificationTokenByUserID(ctx, app.pool, registerResp.Data.ID); err != nil {
		t.Fatalf("failed to delete email verification token: %s", err)
	}

	tokenString, err := token.GenerateVerificationToken()
	if err != nil {
		t.Fatalf("failed to generate email verification token: %s", err)
	}

	tokenHash := token.HashToken(tokenString)

	if err = repository.CreateEmailVerificationToken(ctx, app.pool, tokenHash, registerResp.Data.ID); err != nil {
		t.Fatalf("failed to create email verification token: %s", err)
	}

	verifyURLPathWithToken := fmt.Sprintf(verifyURLPath, tokenString)

	verifyUserWriter := doJSON(app.r, http.MethodPost, verifyURLPathWithToken, nil, "")

	if verifyUserWriter.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", verifyUserWriter.Code, verifyUserWriter.Body.String())
	}

	loginRequestBodyString := fmt.Sprintf(`{"email":"%s","password":"%s"}`, email, password)

	loginRequestBody := strings.NewReader(loginRequestBodyString)

	loginWriter := doJSON(app.r, http.MethodPost, loginURLPath, loginRequestBody, "")

	if loginWriter.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", loginWriter.Code, loginWriter.Body.String())
	}

	if err := json.Unmarshal(loginWriter.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("decode login body: %v; raw=%s", err, registerWriter.Body.String())
	}

	if loginResp.Data.AccessToken == "" {
		t.Fatalf("expected accessToken, body=%s", loginWriter.Body.String())
	}

	t.Cleanup(func() {
		_, _ = app.pool.Exec(context.Background(), `DELETE FROM users WHERE email = $1`, email)
	})
	return loginResp.Data.AccessToken
}

func TestRegisterAndLoginGate(t *testing.T) {
	app := setupTestApp(t)

	randEmailGenerator := generateRandomEmail()
	username := generateRandomUsername()
	password := "MyPass234#"
	r := app.r

	bodyString := fmt.Sprintf(`{"email":"%s","password":"%s","username":"%s"}`, randEmailGenerator, password, username)
	body := strings.NewReader(bodyString)
	registerWriter := doJSON(r, http.MethodPost, "/api/v1/auth/register", body, "")

	if registerWriter.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", registerWriter.Code, registerWriter.Body.String())
	}

	loginBodyString := fmt.Sprintf(`{"email":"%s","password":"%s"}`, randEmailGenerator, password)

	loginBody := strings.NewReader(loginBodyString)
	loginWriter := doJSON(r, http.MethodPost, "/api/v1/auth/login", loginBody, "")

	if loginWriter.Code != http.StatusForbidden {
		t.Fatalf("status = %d, body = %s", loginWriter.Code, loginWriter.Body.String())
	}

	tokenString, err := token.GenerateVerificationToken()
	if err != nil {
		t.Fatalf("Generating token failed %v", err)
	}

	ctx := context.Background()
	tokenHash := token.HashToken(tokenString)
	user, err := repository.GetUserByEmail(ctx, app.pool, randEmailGenerator)
	if err != nil {
		t.Fatalf("Failed to get user by email %v", err)
	}

	err = repository.DeleteEmailVerificationTokenByUserID(ctx, app.pool, user.ID)
	if err != nil {
		t.Fatalf("Failed to delete email verification token %v", err)
	}

	err = repository.CreateEmailVerificationToken(ctx, app.pool, tokenHash, user.ID)
	if err != nil {
		t.Fatalf("Failed to create email verification token %v", err)
	}

	verifyURLPath := fmt.Sprintf("/api/v1/auth/verify-email?token=%s", tokenString)
	verifyEmailWriter := doJSON(r, http.MethodPost, verifyURLPath, nil, "")

	if verifyEmailWriter.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", verifyEmailWriter.Code, verifyEmailWriter.Body.String())
	}

	loginSuccessBody := strings.NewReader(loginBodyString)
	loginSuccessWriter := doJSON(r, http.MethodPost, "/api/v1/auth/login", loginSuccessBody, "")

	if loginSuccessWriter.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", loginSuccessWriter.Code, loginSuccessWriter.Body.String())
	}

	var loginResp handler.LoginResponse
	if err := json.Unmarshal(loginSuccessWriter.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("decode login body: %v; raw=%s", err, loginSuccessWriter.Body.String())
	}

	if loginResp.Data.AccessToken == "" {
		t.Fatalf("expected accessToken, body=%s", loginSuccessWriter.Body.String())
	}

	if loginResp.Data.RefreshToken == "" {
		t.Fatalf("expected refreshToken, body=%s", loginSuccessWriter.Body.String())
	}

	t.Cleanup(func() {
		_, _ = app.pool.Exec(context.Background(),
			`DELETE FROM users WHERE email = $1`, randEmailGenerator)
	})
}

func TestLinkOwnershipIDOR(t *testing.T) {
	createLinkURLPath := "/api/v1/links"
	deleteLinkURLPath := "/api/v1/links/%d"
	getLinkURLPath := "/api/v1/links/%d"
	var createLinkResp handler.CreateLinkResponse

	app := setupTestApp(t)
	password := "MyPass234#"

	tokenA := registerVerifiedUser(t, app, password)
	tokenB := registerVerifiedUser(t, app, password)

	createLinkBody := strings.NewReader(`{"long_url":"https://www.linkedin.com"}`)

	createLinkWriter := doJSON(app.r, http.MethodPost, createLinkURLPath, createLinkBody, tokenA)

	if createLinkWriter.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", createLinkWriter.Code, createLinkWriter.Body.String())
	}

	if err := json.Unmarshal(createLinkWriter.Body.Bytes(), &createLinkResp); err != nil {
		t.Fatalf("decode create link body: %v; raw=%s", err, createLinkWriter.Body.String())
	}

	deleteLinkURLPath = fmt.Sprintf(deleteLinkURLPath, createLinkResp.Data.ID)

	deleteLinkWriter := doJSON(app.r, http.MethodDelete, deleteLinkURLPath, nil, tokenB)

	if deleteLinkWriter.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body = %s", deleteLinkWriter.Code, deleteLinkWriter.Body.String())
	}

	getLinkURLPath = fmt.Sprintf(getLinkURLPath, createLinkResp.Data.ID)

	getLinkWriter := doJSON(app.r, http.MethodGet, getLinkURLPath, nil, tokenB)

	if getLinkWriter.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body = %s", getLinkWriter.Code, getLinkWriter.Body.String())
	}

	deleteLinkTokenAWriter := doJSON(app.r, http.MethodDelete, deleteLinkURLPath, nil, tokenA)

	if deleteLinkTokenAWriter.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", deleteLinkTokenAWriter.Code, deleteLinkTokenAWriter.Body.String())
	}

}
