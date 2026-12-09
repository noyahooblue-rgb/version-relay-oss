package jfrog

import (
	"encoding/base64"
	"strings"
)

// fakeAccessToken builds a JWT-shaped access token with made-up claims at run time, so no
// token-shaped literal (real or recorded) lives in the source.
func fakeAccessToken() string {
	enc := base64.RawURLEncoding.EncodeToString
	header := `{"alg":"RS256","typ":"JWT","kid":"fake"}`
	claims := `{"sub":"jfac@000000000000probe","scp":"member-of-groups:*","aud":"jfrt@*",` +
		`"iss":"jfac@demo-issuer","exp":4102444800,"iat":1700000000,"jti":"fake-jti-1"}`
	return strings.Join([]string{enc([]byte(header)), enc([]byte(claims)), "ZmFrZS1zaWduYXR1cmU"}, ".")
}
