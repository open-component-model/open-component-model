package fetch

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseChallenge(t *testing.T) {
	tests := []struct {
		name    string
		headers []string
		want    Challenge
	}{
		{"none", nil, Challenge{}},
		{
			"bearer as registries send it",
			[]string{`Bearer realm="https://auth.example/token",service="registry.example",scope="repository:team/app:pull"`},
			Challenge{Bearer: true, Realm: "https://auth.example/token", Service: "registry.example", Scope: "repository:team/app:pull"},
		},
		{
			"a scope with a comma, spaces and another order",
			[]string{`bearer scope="repository:team/app:pull,push", service="registry.example" , realm="https://auth.example/token"`},
			Challenge{Bearer: true, Realm: "https://auth.example/token", Service: "registry.example", Scope: "repository:team/app:pull,push"},
		},
		{"unquoted values", []string{`Bearer realm=https://auth.example/token,service=registry`}, Challenge{Bearer: true, Realm: "https://auth.example/token", Service: "registry"}},
		{"basic", []string{`Basic realm="Registry Realm"`}, Challenge{Basic: true}},
		{
			"both, in two headers",
			[]string{`Basic realm="registry"`, `Bearer realm="https://auth.example/token"`},
			Challenge{Basic: true, Bearer: true, Realm: "https://auth.example/token"},
		},
		{"bearer without realm is none", []string{`Bearer service="registry"`}, Challenge{}},
		{"another scheme", []string{`Negotiate`}, Challenge{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := http.Header{}
			for _, value := range tt.headers {
				header.Add("WWW-Authenticate", value)
			}
			require.Equal(t, tt.want, ParseChallenge(header))
		})
	}
}

func TestRequestToken(t *testing.T) {
	const secret = "long-lived-registry-login"
	var asked *http.Request
	answer := `{"token":"issued-token","expires_in":300,"issued_at":"2001-01-01T00:00:00Z"}`
	status := http.StatusOK
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(service.Close)
	challenge := Challenge{Bearer: true, Realm: service.URL + "/token?account=x", Service: "registry.example", Scope: "repository:other:push"}

	t.Run("with a credential", func(t *testing.T) {
		before := time.Now()
		issued, err := RequestToken(t.Context(), service.Client(), TokenRequest{
			Challenge: challenge, Scope: PullScope("team/app"), Username: "puller", Secret: secret, PlainHTTP: true,
		})
		require.NoError(t, err)
		require.Equal(t, "issued-token", issued.Value)
		// By the clock of this process, whatever the token service says it is.
		require.WithinDuration(t, before.Add(5*time.Minute), issued.ExpiresAt, time.Minute)

		user, sent, ok := asked.BasicAuth()
		require.True(t, ok)
		require.Equal(t, "puller", user)
		require.Equal(t, secret, sent)
		query := asked.URL.Query()
		require.Equal(t, "registry.example", query.Get("service"))
		require.Equal(t, "repository:team/app:pull", query.Get("scope"), "the scope that is asked for, not that of the challenge")
		require.Equal(t, "x", query.Get("account"), "the realm keeps its own parameters")
	})
	t.Run("anonymous, and the other name of the token", func(t *testing.T) {
		answer = `{"access_token":"other-name"}`
		before := time.Now()
		issued, err := RequestToken(t.Context(), service.Client(), TokenRequest{Challenge: challenge, Scope: PullScope("team/app"), PlainHTTP: true})
		require.NoError(t, err)
		require.Equal(t, "other-name", issued.Value)
		require.WithinDuration(t, before.Add(DefaultTokenLifetime), issued.ExpiresAt, 30*time.Second)
		_, _, ok := asked.BasicAuth()
		require.False(t, ok)
	})
	t.Run("refused", func(t *testing.T) {
		status, answer = http.StatusUnauthorized, `{"details":"incorrect username or secret for puller"}`
		defer func() { status = http.StatusOK }()
		_, err := RequestToken(t.Context(), service.Client(), TokenRequest{Challenge: challenge, Username: "puller", Secret: secret, PlainHTTP: true})
		var refused *TokenError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusUnauthorized, refused.Status)
		require.NotContains(t, err.Error(), secret)
	})
	t.Run("an answer that is no token says nothing of its content", func(t *testing.T) {
		for _, body := range []string{`{"token":"half a docu`, `{}`, `[]`} {
			answer = body
			_, err := RequestToken(t.Context(), service.Client(), TokenRequest{Challenge: challenge, PlainHTTP: true})
			require.Error(t, err)
			require.NotContains(t, err.Error(), "half a docu")
		}
	})
	t.Run("a token service in the clear needs to be allowed", func(t *testing.T) {
		asked = nil
		_, err := RequestToken(t.Context(), service.Client(), TokenRequest{Challenge: challenge, Username: "puller", Secret: secret})
		require.ErrorContains(t, err, "not reached over https")
		require.Nil(t, asked, "the credential was not sent")
	})
	t.Run("no token service", func(t *testing.T) {
		_, err := RequestToken(t.Context(), service.Client(), TokenRequest{Challenge: Challenge{Basic: true}})
		require.ErrorContains(t, err, "names no token service")
		_, err = RequestToken(t.Context(), service.Client(), TokenRequest{Challenge: Challenge{Bearer: true, Realm: "https://user:x@auth.example/token"}})
		require.ErrorContains(t, err, "user information")
	})
}
