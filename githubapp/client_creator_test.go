// Copyright 2026 Palantir Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package githubapp

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gregjones/httpcache"
)

func TestCacheDoesNotStoreServerErrors(t *testing.T) {
	tests := map[string]struct {
		AlwaysValidate       bool
		CacheControl         string
		ExpectedCacheControl string
	}{
		"useFreshCachedResponses": {
			AlwaysValidate:       false,
			CacheControl:         "public, max-age=3600, must-revalidate",
			ExpectedCacheControl: "public, max-age=3600, must-revalidate, no-store",
		},
		"alwaysValidateCachedResponses": {
			AlwaysValidate:       true,
			CacheControl:         "public, max-age=3600, must-revalidate",
			ExpectedCacheControl: "public, max-age=0, must-revalidate, no-store",
		},
		"noStoreAlreadyPresent": {
			AlwaysValidate:       false,
			CacheControl:         "public, max-age=3600, must-revalidate, no-store",
			ExpectedCacheControl: "public, max-age=3600, must-revalidate, no-store",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			const requestURL = "https://api.github.com/resource"

			memoryCache := httpcache.NewMemoryCache()
			responseDate := time.Now().UTC().Format(http.TimeFormat)
			responses := []cacheTestResponse{
				{
					Status: http.StatusInternalServerError,
					Header: http.Header{
						"Cache-Control": {test.CacheControl},
						"Date":          {responseDate},
						"Etag":          {`"server-error"`},
					},
				},
				{
					Status: http.StatusOK,
					Header: http.Header{
						"Cache-Control": {"public, max-age=3600"},
						"Date":          {responseDate},
						"Etag":          {`"success"`},
					},
				},
			}
			if test.AlwaysValidate {
				responses = append(responses, cacheTestResponse{
					Status:              http.StatusNotModified,
					ExpectedIfNoneMatch: `"success"`,
				})
			}

			calls := 0
			mockTransport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				response := responses[calls]
				calls++
				if actual := req.Header.Get("If-None-Match"); actual != response.ExpectedIfNoneMatch {
					t.Errorf("incorrect validator on transport call %d: expected %q, actual %q",
						calls, response.ExpectedIfNoneMatch, actual)
				}
				return newCacheTestResponse(response.Status, response.Header), nil
			})

			client := &http.Client{Transport: mockTransport}
			applyMiddleware(client, [][]ClientMiddleware{{
				cache(func() httpcache.Cache { return memoryCache }),
				cacheControl(test.AlwaysValidate),
			}})

			firstResp := assertCacheTestRequest(t, client, requestURL, http.StatusInternalServerError)
			if actual := firstResp.Header.Get("Cache-Control"); actual != test.ExpectedCacheControl {
				t.Errorf("incorrect Cache-Control header: expected %q, actual %q", test.ExpectedCacheControl, actual)
			}

			assertCacheTestRequest(t, client, requestURL, http.StatusOK)
			if expected, actual := 2, calls; actual != expected {
				t.Fatalf("incorrect underlying call count after retry: expected %d, actual %d", expected, actual)
			}

			assertCacheTestRequest(t, client, requestURL, http.StatusOK)
			if expected, actual := len(responses), calls; actual != expected {
				t.Errorf("incorrect final underlying call count: expected %d, actual %d", expected, actual)
			}
		})
	}
}

type cacheTestResponse struct {
	Status              int
	Header              http.Header
	ExpectedIfNoneMatch string
}

func newCacheTestResponse(status int, header http.Header) *http.Response {
	recorder := httptest.NewRecorder()
	maps.Copy(recorder.Header(), header)
	recorder.WriteHeader(status)
	return recorder.Result()
}

func assertCacheTestRequest(
	t *testing.T,
	client *http.Client,
	requestURL string,
	expectedStatus int,
) *http.Response {
	resp, err := client.Get(requestURL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}
	if actual := resp.StatusCode; actual != expectedStatus {
		t.Fatalf("incorrect response status: expected %d, actual %d", expectedStatus, actual)
	}
	return resp
}

func TestScopedCacheSurvivesTokenRotationAndDoesNotStoreAuth(t *testing.T) {
	const requestURL = "https://api.github.com/repos/palantir/go-githubapp/issues/437"

	memoryCache := httpcache.NewMemoryCache()
	responseDate := time.Now().UTC().Format(http.TimeFormat)

	tokens := []string{"token secret-1", "token secret-2"}
	authCalls := 0
	rotatingAuth := func(next http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			tok := tokens[authCalls]
			authCalls++
			// Intentionally mutate req.Header in place to verify cloneRequest isolates httpcache.
			req.Header.Set("Authorization", tok)
			return next.RoundTrip(req)
		})
	}

	upstreamCalls := 0
	var seenAuth []string
	mockTransport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		upstreamCalls++
		seenAuth = append(seenAuth, req.Header.Get("Authorization"))
		return newCacheTestResponse(http.StatusOK, http.Header{
			"Cache-Control": {"private, max-age=3600"},
			"Date":          {responseDate},
			"Etag":          {`W/"etag-1"`},
			"Vary":          {"Accept, Authorization"},
		}), nil
	})

	cc := &clientCreator{integrationID: 10}
	WithClientCachingV2(func() httpcache.Cache { return memoryCache })(cc)

	client := &http.Client{Transport: mockTransport}
	applyMiddleware(client, [][]ClientMiddleware{
		cc.buildAuthAndCacheMiddleware(rotatingAuth, "installation_10_100_"),
	})

	first := assertCacheTestRequest(t, client, requestURL, http.StatusOK)
	if first.Header.Get(httpcache.XFromCache) != "" {
		t.Fatalf("first response unexpectedly served from cache")
	}
	if upstreamCalls != 1 || len(seenAuth) != 1 || seenAuth[0] != "token secret-1" {
		t.Fatalf("unexpected first upstream call: calls=%d auth=%v", upstreamCalls, seenAuth)
	}

	cachedBytes, ok := memoryCache.Get("installation_10_100_" + requestURL)
	if !ok {
		t.Fatalf("expected scoped cache entry to exist")
	}
	if bytes.Contains(cachedBytes, []byte("secret-1")) {
		t.Fatalf("cached entry leaked authorization token: %s", string(cachedBytes))
	}

	second := assertCacheTestRequest(t, client, requestURL, http.StatusOK)
	if second.Header.Get(httpcache.XFromCache) == "" {
		t.Fatalf("second response expected from cache after token rotation")
	}
	if upstreamCalls != 1 {
		t.Fatalf("expected 1 upstream call total, got %d", upstreamCalls)
	}
}

func TestScopedCacheIsolatesInstallations(t *testing.T) {
	const requestURL = "https://api.github.com/repos/palantir/private/issues/1"

	sharedCache := httpcache.NewMemoryCache()
	responseDate := time.Now().UTC().Format(http.TimeFormat)

	makeClient := func(scope, owner string, calls *int) *http.Client {
		auth := func(next http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				req.Header.Set("Authorization", "token "+owner)
				return next.RoundTrip(req)
			})
		}
		mock := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			*calls++
			return newCacheTestResponse(http.StatusOK, http.Header{
				"Cache-Control": {"private, max-age=3600"},
				"Date":          {responseDate},
				"Vary":          {"Authorization"},
				"X-Owner":       {owner},
			}), nil
		})
		cc := &clientCreator{integrationID: 10}
		WithClientCachingV2(func() httpcache.Cache { return sharedCache })(cc)
		c := &http.Client{Transport: mock}
		applyMiddleware(c, [][]ClientMiddleware{cc.buildAuthAndCacheMiddleware(auth, scope)})
		return c
	}

	calls := 0
	clientA := makeClient("installation_10_100_", "install-100", &calls)
	clientB := makeClient("installation_10_200_", "install-200", &calls)

	respA1 := assertCacheTestRequest(t, clientA, requestURL, http.StatusOK)
	if got := respA1.Header.Get("X-Owner"); got != "install-100" {
		t.Fatalf("expected install-100, got %q", got)
	}

	respB1 := assertCacheTestRequest(t, clientB, requestURL, http.StatusOK)
	if got := respB1.Header.Get("X-Owner"); got != "install-200" {
		t.Fatalf("cross-installation cache leak: expected install-200, got %q", got)
	}
	if respB1.Header.Get(httpcache.XFromCache) != "" {
		t.Fatalf("clientB unexpectedly got cached response from clientA")
	}
	if calls != 2 {
		t.Fatalf("expected 2 upstream calls, got %d", calls)
	}

	respA2 := assertCacheTestRequest(t, clientA, requestURL, http.StatusOK)
	if respA2.Header.Get(httpcache.XFromCache) == "" || respA2.Header.Get("X-Owner") != "install-100" {
		t.Fatalf("expected cached install-100 response on retry")
	}
	if calls != 2 {
		t.Fatalf("expected no extra upstream call on cache hit, got %d", calls)
	}
}

func TestCachePreferLastModified(t *testing.T) {
	const (
		requestURL   = "https://api.github.com/repos/palantir/go-githubapp/issues/437"
		lastModified = "Mon, 14 Oct 2024 01:13:57 GMT"
	)

	tests := map[string]struct {
		InitialHeaders          http.Header
		ExpectedIfModifiedSince string
		ExpectedIfNoneMatch     string
	}{
		"stripsETagWhenLastModifiedPresent": {
			InitialHeaders: http.Header{
				"Cache-Control": {"private, max-age=60"},
				"Etag":          {`W/"auth-bound-etag"`},
				"Last-Modified": {lastModified},
			},
			ExpectedIfModifiedSince: lastModified,
			ExpectedIfNoneMatch:     "",
		},
		"keepsETagWhenLastModifiedAbsent": {
			InitialHeaders: http.Header{
				"Cache-Control": {"private, max-age=60"},
				"Etag":          {`W/"only-etag"`},
			},
			ExpectedIfModifiedSince: "",
			ExpectedIfNoneMatch:     `W/"only-etag"`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			memoryCache := httpcache.NewMemoryCache()
			responseDate := time.Now().UTC().Format(http.TimeFormat)

			calls := 0
			mock := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					h := tc.InitialHeaders.Clone()
					h.Set("Date", responseDate)
					return newCacheTestResponse(http.StatusOK, h), nil
				}
				if got := req.Header.Get("If-Modified-Since"); got != tc.ExpectedIfModifiedSince {
					t.Errorf("If-Modified-Since: expected %q, got %q", tc.ExpectedIfModifiedSince, got)
				}
				if got := req.Header.Get("If-None-Match"); got != tc.ExpectedIfNoneMatch {
					t.Errorf("If-None-Match: expected %q, got %q", tc.ExpectedIfNoneMatch, got)
				}
				return newCacheTestResponse(http.StatusNotModified, http.Header{"Date": {responseDate}}), nil
			})

			cc := &clientCreator{integrationID: 10}
			WithClientCachingV2(
				func() httpcache.Cache { return memoryCache },
				WithCacheAlwaysValidate(true),
				WithCachePreferLastModified(true),
			)(cc)

			client := &http.Client{Transport: mock}
			applyMiddleware(client, [][]ClientMiddleware{cc.cacheMiddleware("installation_10_100_")})

			assertCacheTestRequest(t, client, requestURL, http.StatusOK)
			second := assertCacheTestRequest(t, client, requestURL, http.StatusOK)
			if second.Header.Get(httpcache.XFromCache) == "" {
				t.Fatalf("expected 304 revalidated response to be marked from cache")
			}
			if calls != 2 {
				t.Fatalf("expected 2 upstream calls, got %d", calls)
			}
		})
	}
}
