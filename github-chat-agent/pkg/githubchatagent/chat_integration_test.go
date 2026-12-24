/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package githubchatagent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/sdk"
)

func TestChatAuthorizationResumesOriginalTurn(t *testing.T) {
	for _, scenario := range []string{"needs_authorization", "already_ready", "logout_during_completion"} {
		t.Run(scenario, func(t *testing.T) { testChatGitHubUser(t, scenario) })
	}
}

func testChatGitHubUser(t *testing.T, scenario string) {
	const (
		origin     = "https://chat.example.test"
		prompt     = "What is my GitHub username?"
		plain      = "Say hello without using a tool."
		state      = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
		completion = "fixture-browser-continuation"
		launch     = "https://github.com/login/oauth/authorize?state=" + state
	)
	var authorized, completing atomic.Bool
	authorized.Store(scenario == "already_ready")
	var modelCalls, exchanges, resourceCalls, completions, githubCalls atomic.Int32
	completionStarted, releaseCompletion, completionCanceled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	tlsServer := httptest.NewTLSServer(mux)
	defer tlsServer.Close()
	release := sync.OnceFunc(func() { close(releaseCompletion) })
	defer release()
	write := func(w http.ResponseWriter, s string) {
		t.Helper()
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, s); err != nil {
			t.Error("fixture response could not be written")
		}
	}
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Authorization") != "Bearer test-model-key" {
			t.Error("model request lacks its own authentication")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, secret := range []string{"test-agent-token", "test-id-token", "test-principal", "test-github-token", state, completion} {
			if bytes.Contains(body, []byte(secret)) {
				t.Error("delegation material reached the model")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		switch modelCalls.Add(1) {
		case 1:
			if !bytes.Contains(body, []byte(prompt)) || !bytes.Contains(body, []byte(`"tool_choice":"auto"`)) || !bytes.Contains(body, []byte(`"name":"get_github_user"`)) {
				t.Error("first model call must receive the prompt and the optional GitHub tool")
			}
			write(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"fixture-call","type":"function","function":{"name":"get_github_user","arguments":"{}"}}]}}]}`)
		case 2:
			var payload struct {
				ToolChoice string `json:"tool_choice"`
				Messages   []struct {
					Content    string `json:"content"`
					Role       string `json:"role"`
					ToolCallID string `json:"tool_call_id"`
				} `json:"messages"`
			}
			if json.Unmarshal(body, &payload) != nil || payload.ToolChoice != "none" || len(payload.Messages) != 4 || payload.Messages[1].Content != prompt || payload.Messages[2].Role != "assistant" || payload.Messages[3].Role != "tool" || payload.Messages[3].ToolCallID != "fixture-call" || payload.Messages[3].Content != `{"login":"fixture-octocat"}` {
				t.Error("follow-up must receive the original prompt and the matching, allowlisted GitHub result")
			}
			write(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Your username is fixture-octocat."}}]}`)
		case 3:
			if !bytes.Contains(body, []byte(plain)) {
				t.Error("plain question was not sent to the model")
			}
			write(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Hello!"}}]}`)
		default:
			t.Error("unexpected extra model call")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	mux.HandleFunc("POST /oauth2/exchange-principal-token", func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		var input map[string]string
		if r.Header.Get("Authorization") != "Bearer test-agent-token" || len(r.Header.Values("X-Api-Action-Name")) != 0 ||
			json.NewDecoder(r.Body).Decode(&input) != nil || len(input) != 1 || input["userToken"] != "test-id-token" {
			t.Error("principal exchange must send the Agent Token as Bearer, no action header, and only userToken in JSON")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"accessToken":           "test-principal",
			"accessTokenExpiration": time.Now().Add(time.Hour).UTC(),
			"requestId":             "fixture-exchange",
		}); err != nil {
			t.Error("principal fixture could not be written")
		}
	})
	mux.HandleFunc("POST "+identityapi.GetResourceOAuth2TokenPath, func(w http.ResponseWriter, r *http.Request) {
		resourceCalls.Add(1)
		var input identityapi.GetResourceOAuth2TokenRequest
		if r.Header.Get("Authorization") != "Bearer test-principal" || json.NewDecoder(r.Body).Decode(&input) != nil || input.CredentialProviderName != "github-3lo" || strings.Join(input.RequestedScopes, ",") != "read:user" {
			t.Error("resource polling must reuse the principal and the requested provider and scope")
		}
		if authorized.Load() {
			write(w, `{"ready":{"access_token":"test-github-token","token_type":"Bearer"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(identityapi.GetResourceOAuth2TokenResponse{AuthorizationRequired: &identityapi.OAuth2AuthorizationRequired{
			AuthorizationURL: identityapi.Sensitive(launch), ExpiresAt: time.Now().Add(time.Minute),
		}}); err != nil {
			t.Error("authorization fixture could not be written")
		}
	})
	mux.HandleFunc("POST "+identityapi.CompleteResourceOAuth2AuthorizationPath, func(w http.ResponseWriter, r *http.Request) {
		completions.Add(1)
		var input identityapi.CompleteResourceOAuth2AuthorizationRequest
		if r.Header.Get("Authorization") != "Bearer test-principal" || json.NewDecoder(r.Body).Decode(&input) != nil || input.State != state {
			t.Error("completion must use the original Principal Token and state")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if input.Completion != completion {
			w.WriteHeader(http.StatusBadRequest)
			write(w, `{"error":"fixture-upstream-detail"}`)
			return
		}
		if !completing.CompareAndSwap(false, true) {
			t.Error("completion was submitted more than once")
			w.WriteHeader(http.StatusConflict)
			return
		}
		close(completionStarted)
		select {
		case <-r.Context().Done():
			close(completionCanceled)
			return
		case <-releaseCompletion:
		}
		authorized.Store(true)
		write(w, `{"request_id":"fixture-completion"}`)
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		githubCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-github-token" || !authorized.Load() {
			t.Error("GitHub called without a ready, delegated credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		write(w, `{"login":"fixture-octocat","email":"must-not-be-forwarded@example.test"}`)
	})

	fixtureURL, err := url.Parse(tlsServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	upstream := *tlsServer.Client()
	upstream.Transport = chatTestTransport{upstream.Transport, fixtureURL.Host}
	upstream.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	dir := t.TempDir()
	tokenPath, modelKeyPath := filepath.Join(dir, "agent-token"), filepath.Join(dir, "model-key")
	for path, value := range map[string]string{tokenPath: "test-agent-token", modelKeyPath: "test-model-key"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	identity, err := sdk.NewClient(sdk.WithEndpoint(tlsServer.URL), sdk.WithAgentTokenSource(sdk.FileAgentTokenSource(tokenPath)), sdk.WithHTTPClient(&upstream))
	if err != nil {
		t.Fatal(err)
	}
	model, err := newChatModel(modelConfig{Endpoint: tlsServer.URL + "/v1/chat/completions", Name: "fixture", APIKeyFile: modelKeyPath}, &upstream)
	if err != nil {
		t.Fatal(err)
	}
	sessions := make(map[string]*session)
	for id, duration := range map[string]time.Duration{"test-session": time.Hour, "other-session": time.Hour, "expired-session": -time.Minute} {
		expiry := time.Now().Add(duration)
		ctx, cancel := context.WithDeadline(t.Context(), expiry)
		defer cancel()
		sessions[id] = &session{user: sdk.UserSession{ID: id, IDToken: "test-id-token"}, csrf: "test-csrf", expires: expiry, ctx: ctx, cancel: cancel}
	}
	a := &app{cfg: config{Origin: origin, CredentialProvider: "github-3lo", Scopes: []string{"read:user"}}, http: &upstream, model: model, sdk: identity, sessions: sessions}
	handler := a.handler()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "test-session"})
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	post := func(prompt string) {
		t.Helper()
		body := url.Values{"csrf": {"test-csrf"}, "prompt": {prompt}}.Encode()
		if w := request(http.MethodPost, "/chat", body); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
			t.Fatalf("chat submission returned HTTP %d", w.Code)
		}
	}
	waitForPage := func(marker string) string {
		t.Helper()
		for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			page := request(http.MethodGet, "/", "").Body.String()
			if strings.Contains(page, marker) {
				return page
			}
		}
		t.Fatalf("chat page did not show %q", marker)
		return ""
	}

	callbackPath := func(state, completion string) string {
		return "/github/authorization-complete?" + url.Values{"state": {state}, "completion": {completion}}.Encode()
	}
	callback := func(method, path, cookie string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, origin+path, nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	waitForSignal := func(signal <-chan struct{}, description string) {
		t.Helper()
		select {
		case <-signal:
		case <-time.After(4 * time.Second):
			t.Fatalf("timed out waiting for %s", description)
		}
	}

	validCallback := callbackPath(state, completion)
	if page := request(http.MethodGet, "/", "").Body.String(); strings.Contains(page, "/github-authorization.js") {
		t.Fatal("the page must not attempt authorization before a chat turn requires it")
	}
	post(prompt)
	var turnID string
	if scenario != "already_ready" {
		pending := waitForPage(launch)
		_, tail, _ := strings.Cut(pending, "请求 ID：<code>")
		turnID, _, _ = strings.Cut(tail, "</code>")
		if turnID == "" || strings.Contains(pending, completion) || modelCalls.Load() != 1 || githubCalls.Load() != 0 {
			t.Fatal("turn must show only its authorization link before GitHub or the model follow-up")
		}
		if !strings.Contains(pending, `<a id="github-authorization" data-turn="`+turnID+`" href="`+launch+`" target="_blank" rel="noopener noreferrer">去 GitHub 授权</a>`) ||
			!strings.Contains(pending, `<script src="/github-authorization.js" defer></script>`) ||
			!strings.Contains(pending, `<meta http-equiv="refresh" content="2">`) {
			t.Fatal("pending turn must enable automatic authorization, keep the direct link visible and continue refreshing")
		}
		pendingHeaders := request(http.MethodGet, "/", "").Header()
		if !strings.Contains(pendingHeaders.Get("Content-Security-Policy"), "script-src 'self'") || pendingHeaders.Get("Referrer-Policy") != "no-referrer" {
			t.Fatal("pending page must allow the same-origin script without sending a referrer")
		}
		script := request(http.MethodGet, "/github-authorization.js", "")
		if script.Code != http.StatusOK || !strings.HasPrefix(script.Header().Get("Content-Type"), "text/javascript") ||
			!strings.Contains(script.Body.String(), `window.open(link.href, '_blank', 'popup,width=600,height=760,noopener,noreferrer')`) ||
			strings.Contains(script.Body.String(), "about:blank") || strings.Contains(script.Body.String(), launch) {
			t.Fatal("authorization script must open the rendered link directly in a 600 by 760 popup with no opener or referrer")
		}

		if scenario == "needs_authorization" {
			for _, tc := range []struct {
				name, method, path, cookie string
				status                     int
			}{
				{"no_cookie", http.MethodGet, validCallback, "", http.StatusForbidden},
				{"same_user_other_session", http.MethodGet, validCallback, "other-session", http.StatusForbidden},
				{"expired_session", http.MethodGet, validCallback, "expired-session", http.StatusForbidden},
				{"wrong_state", http.MethodGet, callbackPath("B"+state[1:], completion), "test-session", http.StatusForbidden},
				{"head", http.MethodHead, validCallback, "test-session", http.StatusMethodNotAllowed},
				{"duplicate", http.MethodGet, validCallback + "&state=" + state, "test-session", http.StatusBadRequest},
				{"unknown", http.MethodGet, validCallback + "&next=%2Flogin", "test-session", http.StatusBadRequest},
				{"invalid_escape", http.MethodGet, validCallback + "%GG", "test-session", http.StatusBadRequest},
				{"invalid_state_encoding", http.MethodGet, callbackPath(state[:len(state)-1]+"9", completion), "test-session", http.StatusBadRequest},
				{"long_completion", http.MethodGet, callbackPath(state, strings.Repeat("x", 6145)), "test-session", http.StatusBadRequest},
			} {
				t.Run(tc.name, func(t *testing.T) {
					w := callback(tc.method, tc.path, tc.cookie)
					if w.Code != tc.status || w.Header().Get("Location") != "" || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("Cache-Control") != "no-store" || completions.Load() != 0 {
						t.Fatalf("callback must be rejected locally with HTTP %d, got %d", tc.status, w.Code)
					}
				})
			}
			const tampered = "fixture-tampered-continuation"
			w := callback(http.MethodGet, callbackPath(state, tampered), "test-session")
			if w.Code != http.StatusBadGateway || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), tampered) || strings.Contains(w.Body.String(), "fixture-upstream-detail") || authorized.Load() || completions.Load() != 1 ||
				!strings.Contains(w.Body.String(), "GitHub 授权未完成") || strings.Contains(w.Body.String(), "<script") {
				t.Fatal("identity service rejection must leave the turn pending and show a generic error without closing the window")
			}
			waitForPage("去 GitHub 授权</a>")
		}

		result := make(chan *httptest.ResponseRecorder, 1)
		go func() { result <- callback(http.MethodGet, validCallback, "test-session") }()
		waitForSignal(completionStarted, "the backend completion POST")
		if scenario == "logout_during_completion" {
			if w := request(http.MethodPost, "/logout", "csrf=test-csrf"); w.Code != http.StatusSeeOther {
				t.Fatalf("logout returned HTTP %d", w.Code)
			}
			waitForSignal(completionCanceled, "the in-flight completion request to be canceled")
			if w := callback(http.MethodGet, validCallback, "test-session"); w.Code != http.StatusForbidden || completions.Load() != 1 || authorized.Load() || githubCalls.Load() != 0 {
				t.Fatal("the old cookie must not complete the authorization after logout")
			}
			select {
			case w := <-result:
				if w.Code != http.StatusBadGateway {
					t.Fatalf("canceled completion returned HTTP %d", w.Code)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("canceled completion did not return")
			}
			return
		}
		if w := callback(http.MethodGet, validCallback, "test-session"); w.Code != http.StatusForbidden || completions.Load() != 2 {
			t.Fatal("a concurrent callback must not submit a second completion POST")
		}
		const successPath = "/github/authorization-success"
		if w := request(http.MethodGet, successPath, ""); w.Code != http.StatusForbidden {
			t.Fatalf("the success page must not be shown before backend confirmation, got HTTP %d", w.Code)
		}
		release()
		select {
		case w := <-result:
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != successPath || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), completion) {
				t.Fatalf("completion must redirect to a separate success page without OAuth parameters, got HTTP %d, Location %q", w.Code, w.Header().Get("Location"))
			}
		case <-time.After(4 * time.Second):
			t.Fatal("successful completion did not return")
		}
		if w := callback(http.MethodGet, successPath, "other-session"); w.Code != http.StatusForbidden {
			t.Fatalf("another session must not see the success page, got HTTP %d", w.Code)
		}
		success := request(http.MethodGet, successPath, "")
		page := success.Body.String()
		if success.Code != http.StatusOK || !strings.Contains(success.Header().Get("Content-Security-Policy"), "script-src 'self'") ||
			!strings.Contains(page, "GitHub 授权完成") || !strings.Contains(page, "请关闭此窗口，回到原聊天页") ||
			!strings.Contains(page, `<script src="/github-authorization-success.js" defer></script>`) ||
			strings.Contains(page, "<form") || strings.Contains(page, "请求 ID") || strings.Contains(page, state) || strings.Contains(page, completion) {
			t.Fatal("the independent success page must offer automatic closing and a manual fallback without rendering chat or OAuth data")
		}
		closeScript := request(http.MethodGet, "/github-authorization-success.js", "")
		if closeScript.Code != http.StatusOK || !strings.HasPrefix(closeScript.Header().Get("Content-Type"), "text/javascript") ||
			!strings.Contains(closeScript.Body.String(), "GitHub 授权完成，正在关闭…") || !strings.Contains(closeScript.Body.String(), "window.close()") {
			t.Fatal("the success page's script must show the closing notice and attempt to close its own window")
		}
		if w := callback(http.MethodGet, validCallback, "test-session"); w.Code != http.StatusForbidden || completions.Load() != 2 {
			t.Fatal("a completed callback must not be replayable")
		}
	}

	finished := waitForPage("Agent：Your username is fixture-octocat.")
	if turnID != "" && !strings.Contains(finished, "请求 ID：<code>"+turnID+"</code>") {
		t.Fatal("authorization must resume the original turn")
	}
	if !strings.Contains(finished, "GitHub 工具返回：<code>fixture-octocat</code>") || strings.Contains(finished, launch) || strings.Contains(finished, completion) || strings.Contains(finished, "去 GitHub 授权</a>") || exchanges.Load() != 1 || modelCalls.Load() != 2 || githubCalls.Load() != 1 {
		t.Fatal("the finished turn must deliver the actual GitHub result exactly once and have no authorization link")
	}
	if strings.Contains(finished, "/github-authorization.js") {
		t.Fatal("a finished turn must not attempt authorization")
	}
	if scenario == "already_ready" && (completions.Load() != 0 || resourceCalls.Load() != 1) {
		t.Fatal("ready credentials must be used without polling or submitting a completion")
	}
	previousResourceCalls, previousCompletions := resourceCalls.Load(), completions.Load()
	post(plain)
	if w := callback(http.MethodGet, validCallback, "test-session"); w.Code != http.StatusForbidden || completions.Load() != previousCompletions {
		t.Fatal("a callback from a previous turn must not submit a completion")
	}
	plainPage := waitForPage("Agent：Hello!")
	if strings.Contains(plainPage, "去 GitHub 授权</a>") || strings.Contains(plainPage, "/github-authorization.js") {
		t.Fatal("an ordinary reply must not offer or open authorization")
	}
	if exchanges.Load() != 1 || resourceCalls.Load() != previousResourceCalls || modelCalls.Load() != 3 || githubCalls.Load() != 1 {
		t.Fatal("a plain model reply must not request credentials or call GitHub")
	}
}

type chatTestTransport struct {
	transport http.RoundTripper
	host      string
}

func (c chatTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "api.github.com" {
		req = req.Clone(req.Context())
		req.URL.Host = c.host
		req.Host = c.host
	}
	return c.transport.RoundTrip(req)
}
