package obs

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// secretBody is the part of each sample credential that must never be written.
const secretBody = "Zq7Zq7Zq7Zq7Zq7Zq7Zq7Zq7Zq7Zq7Zq7Zq7Zq7Zq7"

// credentialSamples has one sample per credential format Orbit masks.
func credentialSamples() map[string]string {
	b := secretBody
	return map[string]string{
		"bearer":                  "Authorization was Bearer " + b,
		"bearer without boundary": "xBearer " + b,
		"sk":                      "key sk-" + b,
		"short sk-ant":            "key sk-ant-" + b[:12],
		"sk after a word":         "xsk-" + b,
		"telegram bot URL":        "Post https://api.telegram.org/bot123456789:" + b + "/sendMessage failed",
		"api_key=":                "api_key=" + b,
		"api-key=":                "x?api-key=" + b,
		"apikey=":                 "apikey=" + b,
		"token=":                  "token=" + b,
		"secret=":                 "secret=" + b,
		"password=":               "password=" + b,
		"code=":                   "code=" + b,
		"code_verifier=":          "code_verifier=" + b,
		"user id":                 "user-" + b,
		"team id":                 "team-" + b,
		"ghp":                     "ghp_" + b,
		"ghs after a word":        "xghs_" + b,
		"xai":                     "xai-" + b,
		"google":                  "AIza" + b,
		"orbit API token":         "orb_abcdefgh_" + b,
		"orbit access token":      "orb_at_" + b,
		"orbit refresh token":     "orb_rt_" + b,
		"orbit client secret":     "orb_cs_" + b,
		"orbit upload link":       "https://orbit.example.com/api/v1/uploads/orb_up_" + b + "/a.jpg",
		"webhook secret":          "whsec_" + b,
		"private key":             "-----BEGIN EC PRIVATE KEY-----\n" + b + "\n-----END EC PRIVATE KEY-----",
		"cut off private key":     "-----BEGIN PRIVATE KEY-----\n" + b,
	}
}

// credentialContexts puts a credential where a key=value, quoted-value or
// header rule would also match, and could cut it up before its own rule runs.
var credentialContexts = map[string][2]string{
	"alone":                 {"", ""},
	"private_key=":          {"private_key=", ""},
	"access_key=":           {"access_key=", ""},
	"credential=":           {"credential=", ""},
	"credentials=":          {"credentials=", ""},
	"signature=":            {"signature=", ""},
	"token=":                {"token=", ""},
	"secret=":               {"secret=", ""},
	"cookie=":               {"cookie=", ""},
	"authorization=":        {"authorization=", ""},
	"?key=":                 {"https://example.com/x?key=", ""},
	"&sig=":                 {"https://example.com/x?a=1&sig=", ""},
	"double quoted":         {`secret="`, `"`},
	"single quoted":         {`token='`, `'`},
	"quoted private_key":    {`private_key="`, `"`},
	"escaped quoted":        {`secret=\"`, `\"`},
	"JSON field":            {`{"private_key":"`, `"}`},
	"Authorization header":  {"Authorization: ", ""},
	"Cookie header":         {"Cookie: ", ""},
	"quoted header in JSON": {`{"authorization":"`, `"}`},
}

// TestRedactsEveryFormat has each credential in each context, in a message, a
// string attribute and an error, in JSON and text output.
func TestRedactsEveryFormat(t *testing.T) {
	b := secretBody
	for name, sample := range credentialSamples() {
		for where, around := range credentialContexts {
			t.Run(name+"/"+where, func(t *testing.T) {
				secret := around[0] + sample + around[1]
				for _, format := range []string{"json", "text"} {
					var out bytes.Buffer
					log := NewLogger(&out, slog.LevelInfo, format)
					log.Info(secret, "note", secret, "err", errors.New("failed: "+secret))
					log.With("with", secret).WithGroup("g").Info("x", "note", secret)
					if strings.Contains(out.String(), b[:12]) {
						t.Fatalf("leaked in %s: %s", format, out.String())
					}
				}
				if got := RedactString(secret); strings.Contains(got, b[:12]) {
					t.Fatalf("leaked: %s", got)
				}
			})
		}
	}
}

// The session record id is public and ties audit entries together; the
// cookie that signs in is not called that.
func TestKeepsSessionID(t *testing.T) {
	got, err := RedactJSON(map[string]any{"session_id": "ses_01", "session_cookie": "plainvalue"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"session_cookie":"[REDACTED]","session_id":"ses_01"}`; string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	var out bytes.Buffer
	NewLogger(&out, slog.LevelInfo, "json").Info("x", "session_id", "ses_01")
	if !strings.Contains(out.String(), `"session_id":"ses_01"`) {
		t.Fatal(out.String())
	}
}

// A value with no known format is masked by its name alone, also when its
// quotes are escaped, as in JSON inside a string.
func TestRedactsQuotedValues(t *testing.T) {
	for _, s := range []string{
		`password="hunter2"`, `secret=\"hunter2\"`, `token=\\\"hunter2\\\"`, `api_key=\'hunter2\'`,
		`password=\hunter2`, `{"password":"hunter2"}`,
	} {
		t.Run(s, func(t *testing.T) {
			if got := RedactString(s); strings.Contains(got, "hunter2") {
				t.Fatalf("leaked: %s", got)
			}
		})
	}
}

// Attributes are hidden by their key, whatever the value looks like.
func TestRedactsBySensitiveKey(t *testing.T) {
	for _, key := range []string{"token", "Token_Hash", "tokens", "bot_token_file", "secret", "client_secret", "password", "passwd",
		"api_key", "apikey", "authorization", "cookie", "credentials", "private_key", "access_key", "refresh", "refreshed_with",
		"code", "code_verifier", "authorization_code"} {
		t.Run(key, func(t *testing.T) {
			var out bytes.Buffer
			log := NewLogger(&out, slog.LevelInfo, "json")
			log.Info("x", key, "plainvalue", "n_"+key, errors.New("plainvalue"))
			log.Info("x", slog.Group("g", key, []byte("plainvalue")))
			if key != "code" && key != "authorization_code" && key != "code_verifier" && strings.Contains(out.String(), "plainvalue") {
				t.Fatalf("leaked: %s", out.String())
			}
			if strings.Contains(out.String(), `"`+key+`":"plainvalue"`) {
				t.Fatalf("leaked: %s", out.String())
			}
		})
	}
}

// selfMarshaling is an error that would encode a field its text never shows.
type selfMarshaling struct{}

func (selfMarshaling) Error() string { return "refused" }
func (selfMarshaling) MarshalJSON() ([]byte, error) {
	return []byte(`{"sent":"orb_at_` + secretBody + `"}`), nil
}

func TestErrorsAreLoggedAsText(t *testing.T) {
	var out bytes.Buffer
	NewLogger(&out, slog.LevelInfo, "json").Info("x", "err", selfMarshaling{})
	if !strings.Contains(out.String(), `"err":"refused"`) {
		t.Fatal(out.String())
	}
}

// Audit details are redacted by key and by value and stay valid JSON.
func TestRedactJSON(t *testing.T) {
	got, err := RedactJSON(map[string]any{
		"client_name": "cookie: jar", "token": "plainvalue", "note": "Bearer " + secretBody,
		"nested": []any{map[string]any{"client_secret": "plainvalue", "n": 1234567890123}}, "root": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("invalid JSON %s: %v", got, err)
	}
	for _, bad := range []string{"plainvalue", secretBody, "jar"} {
		if strings.Contains(string(got), bad) {
			t.Errorf("%s leaked: %s", bad, got)
		}
	}
	for _, want := range []string{`"root":true`, `"n":1234567890123`, `"client_name":"cookie: [REDACTED]"`} {
		if !strings.Contains(string(got), want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
}

// Ordinary fields stay readable.
func TestKeepsOrdinaryFields(t *testing.T) {
	var out bytes.Buffer
	log := NewLogger(&out, slog.LevelInfo, "json")
	log.Info("notify.sent", "token_count", 3, "status_code", "200", "error_code", "invalid_grant", "attempt", 2,
		"username", "alice", "client_host", "app.example.com", "err", errors.New("dial tcp: timeout"), "url", "https://example.com/cb?state=s1")
	for _, want := range []string{`"msg":"notify.sent"`, `"service":"orbit"`, `"token_count":3`, `"status_code":"200"`, `"error_code":"invalid_grant"`,
		`"attempt":2`, `"username":"alice"`, `"client_host":"app.example.com"`, `"err":"dial tcp: timeout"`, "state=s1", `Z","level":"INFO"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %s in %s", want, out.String())
		}
	}
}
