package platform

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFacebookBusinessLoginAuthURLUsesConfigurationWithoutClassicScopes(t *testing.T) {
	adapter := NewFacebookAdapter("app-id", "app-secret", "https://app.example/api/v1/accounts/facebook/callback")
	adapter.configID = "business-config"

	authURL, _ := adapter.GenerateAuthURL("opaque-state")
	parsed, err := url.Parse(authURL)
	require.NoError(t, err)
	query := parsed.Query()
	require.Equal(t, "business-config", query.Get("config_id"))
	require.Equal(t, "true", query.Get("override_default_response_type"))
	require.Equal(t, "code", query.Get("response_type"))
	require.Equal(t, "opaque-state", query.Get("state"))
	require.Equal(t, "app-id", query.Get("client_id"))
	require.Equal(t, "https://app.example/api/v1/accounts/facebook/callback", query.Get("redirect_uri"))
	require.Empty(t, query.Get("scope"))
	require.Empty(t, query.Get("auth_type"))
}

func TestFacebookClassicLoginAuthURLRetainsExistingScopes(t *testing.T) {
	adapter := NewFacebookAdapter("app-id", "app-secret", "https://app.example/callback")
	authURL, _ := adapter.GenerateAuthURL("opaque-state")
	query := mustParseQuery(t, authURL)
	require.Equal(t, strings.Join(facebookScopes(), ","), query.Get("scope"))
	require.Equal(t, "rerequest", query.Get("auth_type"))
	require.Empty(t, query.Get("config_id"))
	require.Empty(t, query.Get("override_default_response_type"))
}

func TestFacebookBusinessLoginExchangeSupportsUserAndSystemUserTokens(t *testing.T) {
	t.Setenv("META_GRAPH_API_VERSION", "v25.0")
	for _, tc := range []struct {
		name         string
		tokenType    string
		wantExchange bool
		wantToken    string
		wantConnType string
	}{
		{name: "user token", tokenType: "USER", wantExchange: true, wantToken: "long-token", wantConnType: "facebook_login"},
		{name: "system user token", tokenType: "SYSTEM_USER", wantToken: "short-token", wantConnType: "unified_login"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalClient := httpClient
			t.Cleanup(func() { httpClient = originalClient })
			exchangeCalls, inspections := 0, 0
			httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/v25.0/oauth/access_token":
					exchangeCalls++
					if exchangeCalls == 1 {
						return jsonResponse(req, `{"access_token":"short-token","token_type":"bearer","expires_in":3600}`), nil
					}
					body, _ := io.ReadAll(req.Body)
					form, _ := url.ParseQuery(string(body))
					require.Equal(t, "fb_exchange_token", form.Get("grant_type"))
					require.Equal(t, "short-token", form.Get("fb_exchange_token"))
					return jsonResponse(req, `{"access_token":"long-token","token_type":"bearer","expires_in":5184000}`), nil
				case "/v25.0/debug_token":
					inspections++
					require.Equal(t, "short-token", req.URL.Query().Get("input_token"))
					require.Equal(t, "Bearer app-id|app-secret", req.Header.Get(headerAuthorization))
					return jsonResponse(req, `{"data":{"app_id":"app-id","is_valid":true,"type":"`+tc.tokenType+`","scopes":["pages_show_list","pages_read_engagement","pages_manage_posts"]}}`), nil
				case "/v25.0/me/permissions":
					require.Equal(t, "USER", tc.tokenType)
					require.Equal(t, "Bearer "+tc.wantToken, req.Header.Get(headerAuthorization))
					require.Empty(t, req.URL.Query().Get(oauthParamAccessToken))
					return jsonResponse(req, `{"data":[{"permission":"pages_show_list","status":"granted"},{"permission":"pages_read_engagement","status":"granted"},{"permission":"pages_manage_posts","status":"granted"}]}`), nil
				default:
					t.Fatalf("unexpected request %s", req.URL)
					return nil, nil
				}
			})}
			adapter := NewFacebookAdapter("app-id", "app-secret", "https://app.example/callback")
			adapter.configID = "config-id"
			token, err := adapter.ExchangeCode(context.Background(), "auth-code", nil)
			require.NoError(t, err)
			require.Equal(t, tc.wantToken, token.AccessToken)
			require.Equal(t, tc.wantConnType, token.Extra["connection_type"])
			require.Equal(t, "pages_show_list pages_read_engagement pages_manage_posts", token.Extra["scope"])
			require.Equal(t, 1, inspections)
			if tc.wantExchange {
				require.Equal(t, 2, exchangeCalls)
			} else {
				require.Equal(t, 1, exchangeCalls, "system-user tokens must not be sent through fb_exchange_token")
			}
		})
	}
}

func TestFacebookBusinessLoginRejectsInvalidAndInsufficientGrants(t *testing.T) {
	t.Setenv("META_GRAPH_API_VERSION", "v25.0")
	for _, tc := range []struct {
		name          string
		debugResponse string
		wantError     string
	}{
		{name: "wrong app", debugResponse: `{"data":{"app_id":"other","is_valid":true,"type":"SYSTEM_USER"}}`, wantError: "invalid for this app"},
		{name: "invalid token", debugResponse: `{"data":{"app_id":"app-id","is_valid":false,"type":"SYSTEM_USER"}}`, wantError: "invalid for this app"},
		{name: "missing publish permission", debugResponse: `{"data":{"app_id":"app-id","is_valid":true,"type":"SYSTEM_USER","scopes":["pages_show_list","pages_read_engagement"]}}`, wantError: "pages_manage_posts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalClient := httpClient
			t.Cleanup(func() { httpClient = originalClient })
			httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/v25.0/oauth/access_token":
					return jsonResponse(req, `{"access_token":"system-token","token_type":"bearer"}`), nil
				case "/v25.0/debug_token":
					return jsonResponse(req, tc.debugResponse), nil
				default:
					t.Fatalf("unexpected request %s", req.URL)
					return nil, nil
				}
			})}
			adapter := NewFacebookAdapter("app-id", "do-not-print-this-secret", "https://app.example/callback")
			adapter.configID = "config-id"
			token, err := adapter.ExchangeCode(context.Background(), "auth-code", nil)
			require.ErrorContains(t, err, tc.wantError)
			require.Nil(t, token)
			require.NotContains(t, err.Error(), "system-token")
			require.NotContains(t, err.Error(), "do-not-print-this-secret")
		})
	}
}

func TestFacebookRejectsProviderUploadURLBeforeSendingCredentials(t *testing.T) {
	originalClient := httpClient
	defer func() { httpClient = originalClient }()

	requests := 0
	httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		return jsonResponse(req, `{"video_id":"video-1","upload_url":"https://rupload.facebook.com@evil.example/video-1"}`), nil
	})}

	_, err := NewFacebookAdapter("", "", "").Publish(t.Context(), "page-token", "page-1", &PublishRequest{
		Profile:          "short_video",
		OutputProfile:    "facebook.reel",
		PlatformMediaIDs: []string{"https://media.example/video.mp4"},
		Media:            []MediaItem{{ID: "media-1", MimeType: "video/mp4"}},
	})
	if err == nil || !strings.Contains(err.Error(), "invalid upload URL") {
		t.Fatalf("expected invalid upload URL error, got %v", err)
	}
	if requests != 1 {
		t.Fatalf("credentials were sent after invalid upload URL, requests=%d", requests)
	}
}

func TestFacebookVideoPollKeepsExistingUploadAfterTransientFailure(t *testing.T) {
	originalClient := httpClient
	originalDelay := facebookVideoUploadPollDelay
	defer func() {
		httpClient = originalClient
		facebookVideoUploadPollDelay = originalDelay
	}()
	facebookVideoUploadPollDelay = 0

	statusCalls := 0
	httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/page-1/video_reels"):
			body, _ := io.ReadAll(req.Body)
			form, _ := url.ParseQuery(string(body))
			if form.Get("upload_phase") == "start" {
				return jsonResponse(req, `{"video_id":"video-1","upload_url":"https://rupload.facebook.com/video-1"}`), nil
			}
			return jsonResponse(req, `{"id":"reel-1"}`), nil
		case req.URL.Host == "rupload.facebook.com":
			return jsonResponse(req, `{"success":true}`), nil
		case strings.HasSuffix(req.URL.Path, "/video-1"):
			statusCalls++
			if statusCalls == 1 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":2}}`)), Request: req}, nil
			}
			return jsonResponse(req, `{"status":{"video_status":"ready","processing_phase":{"status":"complete"}}}`), nil
		default:
			t.Fatalf("unexpected request %s", req.URL.String())
			return nil, nil
		}
	})}

	_, err := NewFacebookAdapter("", "", "").Publish(t.Context(), "page-token", "page-1", &PublishRequest{
		Profile:          "short_video",
		OutputProfile:    "facebook.reel",
		PlatformMediaIDs: []string{"https://media.example/video.mp4"},
		Media:            []MediaItem{{ID: "media-1", MimeType: "video/mp4"}},
	})
	if err != nil {
		t.Fatalf("Publish returned error: %v", err)
	}
	if statusCalls != 2 {
		t.Fatalf("expected two status calls, got %d", statusCalls)
	}
}

func TestFacebookVideoResumeSurfacesConfirmedProviderRejection(t *testing.T) {
	original := httpClient
	defer func() { httpClient = original }()
	for _, stage := range []string{"status", "finish"} {
		t.Run(stage, func(t *testing.T) {
			httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if stage == "finish" && r.Method == http.MethodGet {
					return jsonResponse(r, `{"status":{"video_status":"ready","processing_phase":{"status":"complete"}}}`), nil
				}
				response := jsonResponse(r, `{"error":{"code":10}}`)
				response.StatusCode = http.StatusForbidden
				return response, nil
			})}
			result, err := NewFacebookAdapter("", "", "").ResumePublish(t.Context(), "token", "page", &PublishRequest{OutputProfile: "facebook.reel"}, "fb1:processing:video-1")
			if err == nil || result.SubmissionState != PublishSubmissionRejected || result.ProviderReference == "" {
				t.Fatalf("confirmed %s rejection must retain identity and stop reconciliation: %+v %v", stage, result, err)
			}
		})
	}
}

// Meta can accept the finish call and still answer HTTP 5xx with Graph code 1.
// Only a client error proves the finish was refused.
func TestFacebookReelFinishUnknownErrorIsRejectedOnlyForClientErrors(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		wantStatus     int
		wantSubmission PublishSubmissionState
		wantRetry      PublishRetrySafety
		wantCode       string
	}{
		{"client error", http.StatusBadRequest, http.StatusBadRequest, PublishSubmissionRejected, PublishRetryNever, "meta:rejected:1"},
		{"server error", http.StatusInternalServerError, http.StatusInternalServerError, PublishSubmissionPending, PublishRetryReconcileOnly, "meta:transient:1"},
		{"request timeout", http.StatusRequestTimeout, http.StatusRequestTimeout, PublishSubmissionPending, PublishRetryReconcileOnly, "meta:transient:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := httpClient
			defer func() { httpClient = original }()
			httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.URL.Host == "rupload.facebook.com":
					return jsonResponse(req, `{"success":true}`), nil
				case req.Method == http.MethodGet:
					return jsonResponse(req, `{"status":{"video_status":"ready","uploading_phase":{"status":"complete"}}}`), nil
				}
				body, _ := io.ReadAll(req.Body)
				form, _ := url.ParseQuery(string(body))
				if form.Get("upload_phase") == "start" {
					return jsonResponse(req, `{"video_id":"video-1","upload_url":"https://rupload.facebook.com/video-1"}`), nil
				}
				return jsonResponseWithStatus(req, tc.status, `{"error":{"message":"An unknown error occurred","code":1}}`), nil
			})}

			result, err := NewFacebookAdapter("", "", "").Publish(t.Context(), "page-token", "page-1", &PublishRequest{
				Profile:          "short_video",
				OutputProfile:    "facebook.reel",
				PlatformMediaIDs: []string{"https://media.example/video.mp4"},
				Media:            []MediaItem{{ID: "media-1", MimeType: "video/mp4"}},
			})
			var providerErr *HTTPError
			if !errors.As(err, &providerErr) || providerErr.Code != tc.wantCode || providerErr.StatusCode != tc.wantStatus {
				t.Fatalf("unexpected provider error %v", err)
			}
			if result.SubmissionState != tc.wantSubmission || result.RetrySafety != tc.wantRetry || result.ProviderReference != "fb1:publishing:video-1" {
				t.Fatalf("finish outcome must follow the provider status: %+v", result)
			}
		})
	}
}
