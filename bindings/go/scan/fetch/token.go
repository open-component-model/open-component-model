package fetch

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultTokenLifetime is how long a token is valid whose token service does not
	// say: the token specification of the distribution project sets 60 seconds.
	DefaultTokenLifetime = 60 * time.Second

	// maxTokenResponse bounds the answer of a token service.
	maxTokenResponse = 1 << 20
)

// Challenge is how an OCI registry answers a request it wants a credential for (the
// header WWW-Authenticate of a 401).
type Challenge struct {
	// Bearer reports that the registry takes bearer tokens of a token service.
	Bearer bool
	// Basic reports that the registry takes a user name and a secret with every
	// request. A registry that only does that knows static credentials only.
	Basic bool
	// Realm is the URL of the token service of a Bearer challenge.
	Realm string
	// Service is the name the token service knows the registry by.
	Service string
	// Scope is what the refused request needs, for example
	// "repository:library/alpine:pull". Empty when the registry does not say.
	Scope string
}

// ParseChallenge reads the WWW-Authenticate headers of an answer. A header that names
// neither scheme gives the zero Challenge.
func ParseChallenge(header http.Header) Challenge {
	var challenge Challenge
	for _, value := range header.Values("WWW-Authenticate") {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(value), " ")
		switch strings.ToLower(scheme) {
		case "basic":
			challenge.Basic = true
		case "bearer":
			parameters := challengeParameters(rest)
			if parameters["realm"] == "" || challenge.Bearer {
				continue
			}
			challenge.Bearer = true
			challenge.Realm, challenge.Service, challenge.Scope = parameters["realm"], parameters["service"], parameters["scope"]
		}
	}
	return challenge
}

// challengeParameters reads `key="value",key=value` with quoted values that may hold
// commas and escaped quotes.
func challengeParameters(text string) map[string]string {
	parameters := make(map[string]string)
	for text != "" {
		text = strings.TrimLeft(text, " \t,")
		key, rest, found := strings.Cut(text, "=")
		if !found {
			break
		}
		key = strings.ToLower(strings.TrimSpace(key))
		var value strings.Builder
		if strings.HasPrefix(rest, `"`) {
			rest = rest[1:]
			for rest != "" && rest[0] != '"' {
				if rest[0] == '\\' && len(rest) > 1 {
					rest = rest[1:]
				}
				value.WriteByte(rest[0])
				rest = rest[1:]
			}
			rest = strings.TrimPrefix(rest, `"`)
		} else {
			end := strings.IndexAny(rest, ", \t")
			if end < 0 {
				end = len(rest)
			}
			value.WriteString(rest[:end])
			rest = rest[end:]
		}
		parameters[key] = value.String()
		text = rest
	}
	return parameters
}

// PullScope returns the scope of a token that allows pulling from a repository of a
// registry and nothing else: "repository:<name>:pull".
func PullScope(repository string) string {
	return "repository:" + repository + ":pull"
}

// Token is a bearer token of the token service of a registry.
type Token struct {
	// Value is the token.
	Value string
	// ExpiresAt is when the token stops being accepted, by the clock of this process:
	// the time it was issued at by that clock plus the lifetime the token service
	// names, or DefaultTokenLifetime when it names none.
	ExpiresAt time.Time
}

// TokenRequest asks the token service of a registry for a token.
type TokenRequest struct {
	// Challenge is the Bearer challenge of the registry.
	Challenge Challenge
	// Scope is what the token is for, see PullScope. It is asked for instead of the
	// scope of the challenge.
	Scope string
	// Username and Secret authenticate at the token service. Both empty: the token
	// is asked for anonymously.
	Username, Secret string
	// PlainHTTP allows a token service that is reached without TLS. It is for a
	// registry that is itself read without TLS; credentials then travel in the clear.
	PlainHTTP bool
}

// TokenError is the answer of a token service that issued no token.
type TokenError struct {
	// Status is the HTTP status of the answer.
	Status int
}

func (e *TokenError) Error() string {
	return fmt.Sprintf("the token service answered %d", e.Status)
}

// RequestToken asks a token service for a token, as the token specification of the
// distribution project describes it: GET <realm>?service=<service>&scope=<scope>, with
// basic authentication when the request names a user. An answer other than 200 is a
// [*TokenError]. The secret of the request and the token of the answer are in no error.
func RequestToken(ctx context.Context, client *http.Client, request TokenRequest) (Token, error) {
	if !request.Challenge.Bearer || request.Challenge.Realm == "" {
		return Token{}, errors.New("the registry names no token service")
	}
	realm, err := url.Parse(request.Challenge.Realm)
	switch {
	case err != nil || realm.Host == "":
		return Token{}, fmt.Errorf("the registry names a token service that is no URL: %q", request.Challenge.Realm)
	case realm.User != nil:
		return Token{}, errors.New("the URL of the token service carries user information")
	case realm.Scheme != "https" && (realm.Scheme != "http" || !request.PlainHTTP):
		return Token{}, fmt.Errorf("the token service %s is not reached over https", realm.Redacted())
	}
	query := realm.Query()
	if request.Challenge.Service != "" {
		query.Set("service", request.Challenge.Service)
	}
	if request.Scope != "" {
		query.Set("scope", request.Scope)
	}
	realm.RawQuery = query.Encode()

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return Token{}, fmt.Errorf("ask the token service: %w", err)
	}
	if request.Username != "" || request.Secret != "" {
		httpRequest.SetBasicAuth(request.Username, request.Secret)
	}
	asked := time.Now()
	answer, err := client.Do(httpRequest)
	if err != nil {
		return Token{}, fmt.Errorf("ask the token service: %w", err)
	}
	defer answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(answer.Body, maxTokenResponse))
		return Token{}, &TokenError{Status: answer.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(answer.Body, maxTokenResponse+1))
	if err != nil {
		return Token{}, fmt.Errorf("read the answer of the token service: %w", err)
	}
	if len(body) > maxTokenResponse {
		return Token{}, errors.New("the answer of the token service is too large")
	}
	var issued struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &issued); err != nil {
		// The cause may quote the document, and with it the token.
		return Token{}, errors.New("the answer of the token service is not the JSON document of a token")
	}
	value := issued.Token
	if value == "" {
		value = issued.AccessToken
	}
	if value == "" {
		return Token{}, errors.New("the token service answered without a token")
	}
	lifetime := DefaultTokenLifetime
	if issued.ExpiresIn > 0 {
		lifetime = time.Duration(issued.ExpiresIn) * time.Second
	}
	// Counted from when the token was asked for: the clock of the token service is not
	// the clock the expiry is compared with.
	return Token{Value: value, ExpiresAt: asked.Add(lifetime)}, nil
}
