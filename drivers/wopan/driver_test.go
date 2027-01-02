package template

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/OpenListTeam/wopan-sdk-go"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// woPanMock mimics the WoPan dispatcher: it answers with the documented
// envelope and rejects requests whose User-Agent is not a browser UA, exactly
// like the edge did before the driver applied wopan.DefaultUA.
type woPanMock struct {
	calls      []string
	refreshed  bool
	badUA      int
	refreshURL string
	// expiredToken, when set, is rejected like an expired access token.
	expiredToken string
}

func (m *woPanMock) transport(t *testing.T) http.RoundTripper {
	t.Helper()
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		ua := r.Header.Get("User-Agent")
		if ua != wopan.DefaultUA {
			m.badUA++
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Status:     "403 Forbidden",
				Body:       io.NopCloser(strings.NewReader("forbidden")),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}

		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		var req struct {
			Header struct {
				Key string `json:"key"`
			} `json:"header"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		m.calls = append(m.calls, req.Header.Key)

		data := "{}"
		switch req.Header.Key {
		case wopan.KeyAppRefreshToken:
			m.refreshed = true
			data = `{"access_token":"fedcba9876543210","refresh_token":"new-refresh"}`
		case wopan.KeyAppQueryUser:
			data = `{"userId":"test-user"}`
		case wopan.KeyClassifyRule:
			data = `{"fileTypes":{}}`
		case wopan.KeyGetZoneInfo:
			data = `{"url":"https://example.invalid"}`
		case wopan.KeyFamilyUserCurrentEncode:
			data = `{"defaultHomeId":42}`
		}
		code := "0000"
		if m.expiredToken != "" && req.Header.Key != wopan.KeyAppRefreshToken &&
			r.Header.Get("Accesstoken") == m.expiredToken {
			// The live backend answers an invalid access token with RSP_CODE
			// 1001 on both the api-user and the wohome channel.
			code, data = "1001", "null"
		}
		body := `{"STATUS":"200","RSP":{"RSP_CODE":"` + code + `","RSP_DESC":"","DATA":` + data + `}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	})
}

// newTestClient mirrors Wopan.Init, but injects a mock transport and a token
// callback that does not touch the database.
func newTestClient(d *Wopan, rt http.RoundTripper) {
	d.setupClient("")
	// Keep token refreshes in memory: onTokenRefreshed persists to the storage
	// DB, which is not initialized in unit tests.
	d.client.OnRefreshToken(d.setTokens)
	d.client.SetHttpClient(&http.Client{Transport: rt})
}

func TestInitClientCredentials(t *testing.T) {
	const validAccessToken = "0123456789abcdef"

	tests := []struct {
		name            string
		accessToken     string
		refreshToken    string
		wantRefresh     bool
		wantErr         bool
		wantAccessToken string
		wantFamilyID    string
	}{
		{
			name:            "refresh only",
			refreshToken:    "refresh",
			wantRefresh:     true,
			wantAccessToken: "fedcba9876543210",
			wantFamilyID:    "42",
		},
		{
			name:            "short access token with refresh",
			accessToken:     "short",
			refreshToken:    "refresh",
			wantRefresh:     true,
			wantAccessToken: "fedcba9876543210",
			wantFamilyID:    "42",
		},
		{
			name:            "both tokens",
			accessToken:     validAccessToken,
			refreshToken:    "refresh",
			wantAccessToken: validAccessToken,
			wantFamilyID:    "42",
		},
		{
			name:            "access token only",
			accessToken:     validAccessToken,
			wantAccessToken: validAccessToken,
			wantFamilyID:    "42",
		},
		{
			name:    "no credentials",
			wantErr: true,
		},
		{
			name:        "short access token without refresh",
			accessToken: "short",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &woPanMock{}
			d := &Wopan{Addition: Addition{
				AccessToken:  tt.accessToken,
				RefreshToken: tt.refreshToken,
			}}
			newTestClient(d, mock.transport(t))

			err := d.initClient(context.Background())
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
				if len(mock.calls) != 0 {
					t.Fatalf("expected no dispatcher call on configuration error, got %v", mock.calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("initClient returned error: %v", err)
			}
			if mock.badUA != 0 {
				t.Fatalf("%d request(s) were sent without the browser user agent", mock.badUA)
			}
			if mock.refreshed != tt.wantRefresh {
				t.Fatalf("refresh called = %v, want %v (calls: %v)", mock.refreshed, tt.wantRefresh, mock.calls)
			}
			if len(mock.calls) == 0 {
				t.Fatal("expected dispatcher calls, got none")
			}
			if tt.wantRefresh && mock.calls[0] != wopan.KeyAppRefreshToken {
				t.Fatalf("first call = %q, want %q", mock.calls[0], wopan.KeyAppRefreshToken)
			}
			if d.AccessToken != tt.wantAccessToken {
				t.Fatalf("AccessToken = %q, want %q", d.AccessToken, tt.wantAccessToken)
			}
			if tt.wantRefresh && d.RefreshToken != "new-refresh" {
				t.Fatalf("RefreshToken = %q, want new-refresh", d.RefreshToken)
			}
			if d.defaultFamilyID != tt.wantFamilyID {
				t.Fatalf("defaultFamilyID = %q, want %q", d.defaultFamilyID, tt.wantFamilyID)
			}
		})
	}
}

// TestInitClientRefreshesExpiredAccessToken covers a stored access token that
// has expired while the refresh token is still valid. Only wohome requests
// refresh the token on failure; api-user requests such as AppQueryUser (sent by
// InitData) do not, so init has to reach the server through wohome first.
func TestInitClientRefreshesExpiredAccessToken(t *testing.T) {
	const expiredAccessToken = "0123456789abcdef"

	mock := &woPanMock{expiredToken: expiredAccessToken}
	d := &Wopan{Addition: Addition{
		AccessToken:  expiredAccessToken,
		RefreshToken: "refresh",
	}}
	newTestClient(d, mock.transport(t))

	if err := d.initClient(context.Background()); err != nil {
		t.Fatalf("initClient returned error: %v (calls: %v)", err, mock.calls)
	}
	if !mock.refreshed {
		t.Fatalf("expected the expired access token to be refreshed (calls: %v)", mock.calls)
	}
	if d.AccessToken != "fedcba9876543210" || d.RefreshToken != "new-refresh" {
		t.Fatalf("tokens = %q, %q, want the refreshed pair", d.AccessToken, d.RefreshToken)
	}
	if d.defaultFamilyID != "42" {
		t.Fatalf("defaultFamilyID = %q, want 42", d.defaultFamilyID)
	}
}

func TestResolveUploadZone(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "empty uses server assigned zone", raw: "", want: ""},
		{name: "blank uses server assigned zone", raw: "   ", want: ""},
		{name: "builtin tj", raw: "tj", want: "https://tjupload.pan.wo.cn"},
		{name: "builtin hy", raw: "hy", want: "https://hyupload.pan.wo.cn"},
		{name: "builtin bj", raw: "bj", want: "https://bjupload.pan.wo.cn:30443"},
		{name: "builtin sd", raw: "sd", want: "https://sdupload.pan.wo.cn:30443"},
		{name: "builtin sx", raw: "sx", want: "https://sxupload.pan.wo.cn:30443"},
		{name: "builtin hn", raw: "hn", want: "https://hnupload.pan.wo.cn:30443"},
		{name: "builtin code is case insensitive", raw: " BJ ", want: "https://bjupload.pan.wo.cn:30443"},
		{name: "custom https url", raw: "https://upload.example.com", want: "https://upload.example.com"},
		{name: "custom https url with port", raw: "https://upload.example.com:8443", want: "https://upload.example.com:8443"},
		{name: "trim trailing slash from url", raw: "https://upload.example.com/", want: "https://upload.example.com"},
		{name: "plain http rejected", raw: "http://tjupload.pan.wo.cn", wantErr: true},
		{name: "unknown code rejected", raw: "gz", wantErr: true},
		{name: "missing scheme rejected", raw: "tjupload.pan.wo.cn", wantErr: true},
		{name: "missing host rejected", raw: "https://", wantErr: true},
		{name: "garbage rejected", raw: "https://bad host", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveUploadZone(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("resolveUploadZone(%q) expected an error, got %q", tt.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveUploadZone(%q) returned error: %v", tt.raw, err)
			}
			if got != tt.want {
				t.Fatalf("resolveUploadZone(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestInitClientUploadZone(t *testing.T) {
	ctx := context.Background()

	t.Run("invalid upload zone fails before any request", func(t *testing.T) {
		d := &Wopan{Addition: Addition{
			AccessToken: "0123456789abcdef",
			UploadZone:  "http://tjupload.pan.wo.cn",
		}}
		if err := d.Init(ctx); err == nil {
			t.Fatal("expected Init to reject a non-https upload zone")
		}
		if d.client != nil {
			t.Fatal("expected Init to fail before creating the SDK client")
		}
	})

	t.Run("override skips server zone lookup", func(t *testing.T) {
		mock := &woPanMock{}
		d := &Wopan{Addition: Addition{
			AccessToken: "0123456789abcdef",
			UploadZone:  " bj ",
		}}
		zone, err := resolveUploadZone(d.UploadZone)
		if err != nil {
			t.Fatalf("resolveUploadZone returned error: %v", err)
		}
		d.setupClient(zone)
		d.client.OnRefreshToken(d.setTokens)
		d.client.SetHttpClient(&http.Client{Transport: mock.transport(t)})

		if err := d.initClient(ctx); err != nil {
			t.Fatalf("initClient returned error: %v (calls: %v)", err, mock.calls)
		}
		for _, call := range mock.calls {
			if call == wopan.KeyGetZoneInfo {
				t.Fatalf("GetZoneInfo must not be requested when an upload zone is configured (calls: %v)", mock.calls)
			}
		}
		if d.client.ZoneURL != "https://bjupload.pan.wo.cn:30443" {
			t.Fatalf("ZoneURL = %q, want https://bjupload.pan.wo.cn:30443", d.client.ZoneURL)
		}
	})

	t.Run("empty upload zone still uses server zone", func(t *testing.T) {
		mock := &woPanMock{}
		d := &Wopan{Addition: Addition{
			AccessToken: "0123456789abcdef",
		}}
		newTestClient(d, mock.transport(t))

		if err := d.initClient(ctx); err != nil {
			t.Fatalf("initClient returned error: %v (calls: %v)", err, mock.calls)
		}
		found := false
		for _, call := range mock.calls {
			if call == wopan.KeyGetZoneInfo {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected GetZoneInfo to be requested (calls: %v)", mock.calls)
		}
		if d.client.ZoneURL != "https://example.invalid" {
			t.Fatalf("ZoneURL = %q, want https://example.invalid", d.client.ZoneURL)
		}
	})
}
