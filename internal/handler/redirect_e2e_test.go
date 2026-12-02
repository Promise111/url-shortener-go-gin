package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Promise111/url-shortener-go-gin/internal/handler"
)

func TestPublicRedirectE2E(t *testing.T) {
	createLinkURLPath := "/api/v1/links"
	disableLinkURLPath := "/api/v1/links/%d"
	visitLinkURLPath := "/%s"
	var createLinkResp handler.CreateLinkResponse

	app := setupTestApp(t)

	password := "MyPass234#"

	token := registerVerifiedUser(t, app, password)

	createLinkBody := strings.NewReader(`{"long_url":"https://www.linkedin.com"}`)
	createLinkWriter := doJSON(app.r, http.MethodPost, createLinkURLPath, createLinkBody, token)

	if createLinkWriter.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", createLinkWriter.Code, createLinkWriter.Body.String())
	}

	if err := json.Unmarshal(createLinkWriter.Body.Bytes(), &createLinkResp); err != nil {
		t.Fatalf("decode create link body: %v; raw=%s", err, createLinkWriter.Body.String())
	}

	if createLinkResp.Data.LongURL == "" {
		t.Fatalf("Link URL = %q", createLinkResp.Data.LongURL)
	}

	if createLinkResp.Data.ShortCode == "" {
		t.Fatalf("Link short code = %q", createLinkResp.Data.ShortCode)
	}

	visitLinkOkURLPath := fmt.Sprintf(visitLinkURLPath, createLinkResp.Data.ShortCode)
	visitLinkOKWriter := doJSON(app.r, http.MethodGet, visitLinkOkURLPath, nil, "")

	if visitLinkOKWriter.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, body = %s", visitLinkOKWriter.Code, visitLinkOKWriter.Body.String())
	}

	if loc := visitLinkOKWriter.Header().Get("Location"); loc != createLinkResp.Data.LongURL {
		t.Fatalf("Location = %q, want = %q", loc, createLinkResp.Data.LongURL)
	}

	visitLinkNotFoundURLPath := fmt.Sprintf(visitLinkURLPath, generateRandomUsername())
	visitLinkNotFoundWriter := doJSON(app.r, http.MethodGet, visitLinkNotFoundURLPath, nil, "")

	if visitLinkNotFoundWriter.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body = %s", visitLinkNotFoundWriter.Code, visitLinkNotFoundWriter.Body.String())
	}

	disableLinkURLPath = fmt.Sprintf(disableLinkURLPath, createLinkResp.Data.ID)
	disableLinkBody := strings.NewReader(`{"status":"disabled"}`)
	disableLinkWriter := doJSON(app.r, http.MethodPatch, disableLinkURLPath, disableLinkBody, token)

	if disableLinkWriter.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", disableLinkWriter.Code, disableLinkWriter.Body.String())
	}

	visitDisabledLinkURLPath := fmt.Sprintf(visitLinkURLPath, createLinkResp.Data.ShortCode)
	visitDisabledLinkWriter := doJSON(app.r, http.MethodGet, visitDisabledLinkURLPath, nil, "")

	if visitDisabledLinkWriter.Code != http.StatusGone {
		t.Fatalf("status = %d, body = %s", visitDisabledLinkWriter.Code, visitDisabledLinkWriter.Body.String())
	}
}
