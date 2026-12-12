package logger

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRedactSecrets(t *testing.T) {
	raw := "Authorization: Bearer supersecret999 api_key=sk-1234567890abcdef password=my_pass"
	got := RedactSecrets(raw)
	for _, leak := range []string{"supersecret999", "sk-1234567890abcdef", "my_pass"} {
		if strings.Contains(got, leak) {
			t.Fatalf("expected secret %q to be redacted, got %q", leak, got)
		}
	}
}

func TestRedactSecretsFormatsAndJSONSafety(t *testing.T) {
	cases := []struct {
		name         string
		raw          string
		wantExact    string
		wantNoSubstr []string
		checkJSON    bool
	}{
		{
			name:         "json_bearer_openai_key",
			raw:          `{"error":"Bearer sk-secret123"}`,
			wantExact:    `{"error":"Bearer ***"}`,
			wantNoSubstr: []string{"sk-secret123"},
			checkJSON:    true,
		},
		{
			name:         "json_bearer_token",
			raw:          `{"ok":true,"note":"Bearer super_secret_tok"}`,
			wantExact:    `{"ok":true,"note":"Bearer ***"}`,
			wantNoSubstr: []string{"super_secret_tok"},
			checkJSON:    true,
		},
		{
			name:         "json_array_bearer",
			raw:          `{"arr":["Bearer tok123"]}`,
			wantExact:    `{"arr":["Bearer ***"]}`,
			wantNoSubstr: []string{"tok123"},
			checkJSON:    true,
		},
		{
			name:         "json_nested_escaped_json",
			raw:          `{"detail":"upstream {\"error\":\"Bearer sk-secret123\",\"token\":\"secret_tok\"}"}`,
			wantExact:    `{"detail":"upstream {\"error\":\"Bearer ***\",\"token\":\"***\"}"}`,
			wantNoSubstr: []string{"sk-secret123", "secret_tok"},
			checkJSON:    true,
		},
		{
			name:         "json_nested_escaped_quotes_bearer_and_kv",
			raw:          `{"detail":"Bearer \"tok123\" token=\"sec123\""}`,
			wantExact:    `{"detail":"Bearer \"***\" token=\"***\""}`,
			wantNoSubstr: []string{"tok123", "sec123"},
			checkJSON:    true,
		},
		{
			name:         "json_kv_preserves_non_secrets",
			raw:          `{"api_key":"ghp_secret123","api_key_env":"OPENAI_API_KEY","empty":"","nilval":null,"nested":{"a":1}}`,
			wantExact:    `{"api_key":"***","api_key_env":"OPENAI_API_KEY","empty":"","nilval":null,"nested":{"a":1}}`,
			wantNoSubstr: []string{"ghp_secret123"},
			checkJSON:    true,
		},
		{
			name:      "json_empty_bearer_unchanged",
			raw:       `{"error":"Bearer "}`,
			wantExact: `{"error":"Bearer "}`,
			checkJSON: true,
		},
		{
			name:         "quoted_bearer_double",
			raw:          `Authorization: Bearer "tok123"`,
			wantExact:    `Authorization: Bearer "***"`,
			wantNoSubstr: []string{"tok123"},
		},
		{
			name:         "quoted_bearer_single",
			raw:          `Authorization: Bearer 'tok123'`,
			wantExact:    `Authorization: Bearer '***'`,
			wantNoSubstr: []string{"tok123"},
		},
		{
			name:         "parenthesized_bearer",
			raw:          `auth failed (Bearer tok123)`,
			wantExact:    `auth failed (Bearer ***)`,
			wantNoSubstr: []string{"tok123"},
		},
		{
			name:         "yaml_block_mapping",
			raw:          "auth: Bearer tok123\napi_key: secret123",
			wantExact:    "auth: Bearer ***\napi_key: ***",
			wantNoSubstr: []string{"tok123", "secret123"},
		},
		{
			name:         "yaml_quoted_values",
			raw:          "auth: \"Bearer tok123\"\npassword: 'p@ss'",
			wantExact:    "auth: \"Bearer ***\"\npassword: '***'",
			wantNoSubstr: []string{"tok123", "p@ss"},
		},
		{
			name:         "yaml_flow_mapping",
			raw:          `{auth: Bearer tok123, token: abc123}`,
			wantExact:    `{auth: Bearer ***, token: ***}`,
			wantNoSubstr: []string{"tok123", "abc123"},
		},
		{
			name:         "yaml_flow_sequence",
			raw:          `[Bearer tok123, token=abc123]`,
			wantExact:    `[Bearer ***, token=***]`,
			wantNoSubstr: []string{"tok123", "abc123"},
		},
		{
			name:         "json_password_with_escaped_quote_mid",
			raw:          `{"password": "abc\"def"}`,
			wantExact:    `{"password": "***"}`,
			wantNoSubstr: []string{"abc", "def"},
			checkJSON:    true,
		},
		{
			name:         "json_password_starting_with_escaped_quote",
			raw:          `{"password": "\"abcdef"}`,
			wantExact:    `{"password": "***"}`,
			wantNoSubstr: []string{"abcdef"},
			checkJSON:    true,
		},
		{
			name:         "json_password_with_apostrophe",
			raw:          `{"password": "it's-a-secret"}`,
			wantExact:    `{"password": "***"}`,
			wantNoSubstr: []string{"it's", "a-secret"},
			checkJSON:    true,
		},
		{
			name:         "json_password_single_quoted_value",
			raw:          `{"password": "'secretval'"}`,
			wantExact:    `{"password": "***"}`,
			wantNoSubstr: []string{"secretval"},
			checkJSON:    true,
		},
		{
			name:         "json_api_key_with_escaped_backslash",
			raw:          `{"api_key": "abc\\def"}`,
			wantExact:    `{"api_key": "***"}`,
			wantNoSubstr: []string{"abc", "def"},
			checkJSON:    true,
		},
		{
			name:         "json_api_key_starting_with_escaped_backslash",
			raw:          `{"api_key": "\\abcdef"}`,
			wantExact:    `{"api_key": "***"}`,
			wantNoSubstr: []string{"abcdef"},
			checkJSON:    true,
		},
		{
			name:         "json_api_key_with_unicode_escape",
			raw:          `{"api_key": "abc\u0021def"}`,
			wantExact:    `{"api_key": "***"}`,
			wantNoSubstr: []string{"abc", "def"},
			checkJSON:    true,
		},
		{
			name:         "yaml_password_with_spaces",
			raw:          `password: "secret value with spaces"`,
			wantExact:    `password: "***"`,
			wantNoSubstr: []string{"secret", "value", "spaces"},
		},
		{
			name:         "kv_password_escaped_quote_prefix",
			raw:          `password: "\"secretval\""`,
			wantExact:    `password: "***"`,
			wantNoSubstr: []string{"secretval"},
		},
		{
			name:         "json_triple_backslash_quote_before_value",
			raw:          `{"msg": "foo\\\"password\\\":\\\"secret123\\\""}`,
			wantExact:    `{"msg": "foo\\\"password\\\":\\\"***\\\""}`,
			wantNoSubstr: []string{"secret123"},
			checkJSON:    true,
		},
		{
			name:         "json_triple_backslash_bearer",
			raw:          `{"msg": "foo\\\"Bearer \\\"tok123\\\"\\\""}`,
			wantExact:    `{"msg": "foo\\\"Bearer \\\"***\\\"\\\""}`,
			wantNoSubstr: []string{"tok123"},
			checkJSON:    true,
		},
		{
			name:         "json_nested_escaped_with_escaped_quote_and_backslash",
			raw:          `{"detail":"{\"password\":\"abc\\\"def\",\"api_key\":\"abc\\\\def\",\"token\":\"abc\\u0021def\"}"}`,
			wantExact:    `{"detail":"{\"password\":\"***\",\"api_key\":\"***\",\"token\":\"***\"}"}`,
			wantNoSubstr: []string{"abc", "def"},
			checkJSON:    true,
		},
		{
			name:         "js_single_quoted_kv",
			raw:          `{'password': 'it\'s secret', 'api_key': 'secret123'}`,
			wantExact:    `{'password': '***', 'api_key': '***'}`,
			wantNoSubstr: []string{"secret", "secret123"},
		},
		{
			name:      "json_benign_non_string_and_metadata_fields",
			raw:       `{"token": 42, "secret": true, "password": null, "api_key": {"a": 1}, "token_count": 5, "max_tokens": 100, "api_key_env": "OPENAI_API_KEY"}`,
			wantExact: `{"token": 42, "secret": true, "password": null, "api_key": {"a": 1}, "token_count": 5, "max_tokens": 100, "api_key_env": "OPENAI_API_KEY"}`,
			checkJSON: true,
		},
		{
			name:      "json_empty_escaped_bearer_unchanged",
			raw:       `{"error":"Bearer \"\""}`,
			wantExact: `{"error":"Bearer \"\""}`,
			checkJSON: true,
		},
		{
			name:      "json_trailing_backslash_bearer_unchanged",
			raw:       `{"error":"Bearer \\\""}`,
			wantExact: `{"error":"Bearer \\\""}`,
			checkJSON: true,
		},
		{
			name:      "benign_kv_token_count_max_tokens",
			raw:       "token_count: 5\nmax_tokens: 100",
			wantExact: "token_count: 5\nmax_tokens: 100",
		},
		// Reviewer r3 JSON delimiter safety cases (trailing secret key + delimiter inside string values).
		{
			name:      "reviewer_r3_missing_token_prefix_before_next_field",
			raw:       `{"msg": "missing token: ", "code": 401}`,
			wantExact: `{"msg": "missing token: ", "code": 401}`,
			checkJSON: true,
		},
		{
			name:      "reviewer_r3_bad_password_prefix_before_next_field",
			raw:       `{"error": "invalid password: ", "retry": true}`,
			wantExact: `{"error": "invalid password: ", "retry": true}`,
			checkJSON: true,
		},
		{
			name:      "reviewer_r3_secret_colon_in_err_json",
			raw:       `{"detail": "failed to parse secret: ", "status": "err"}`,
			wantExact: `{"detail": "failed to parse secret: ", "status": "err"}`,
			checkJSON: true,
		},
		{
			name:      "reviewer_r3_api_key_colon_in_err_json",
			raw:       `{"detail": "please provide api_key: ", "ok": false}`,
			wantExact: `{"detail": "please provide api_key: ", "ok": false}`,
			checkJSON: true,
		},
		{
			name:      "reviewer_r3_single_field_trailing_token_colon",
			raw:       `{"msg": "missing token: "}`,
			wantExact: `{"msg": "missing token: "}`,
			checkJSON: true,
		},
		{
			name:      "reviewer_r3_single_field_trailing_password_eq",
			raw:       `{"msg": "missing password="}`,
			wantExact: `{"msg": "missing password="}`,
			checkJSON: true,
		},
		{
			name:      "reviewer_r3_compact_json_trailing_token_colon",
			raw:       `{"msg":"missing token: ","code":401}`,
			wantExact: `{"msg":"missing token: ","code":401}`,
			checkJSON: true,
		},
		{
			name:      "reviewer_r3_single_quoted_dict_trailing_token_colon",
			raw:       `{'msg': 'missing token: ', 'code': 401}`,
			wantExact: `{'msg': 'missing token: ', 'code': 401}`,
		},
		// Challenger r3 secret-leak bypass cases + benign edge cases.
		{
			name:         "json_2level_nested_escaped_quote_in_secret",
			raw:          `{"msg": "foo\\\"password\\\":\\\"abc\\\\\\\"def\\\"\""}`,
			wantExact:    `{"msg": "foo\\\"password\\\":\\\"***\\\"\""}`,
			wantNoSubstr: []string{"abc", "def"},
			checkJSON:    true,
		},
		{
			name:         "json_2level_nested_escaped_backslash_in_secret",
			raw:          `{"msg": "foo\\\"api_key\\\":\\\"abc\\\\\\\\def\\\"\""}`,
			wantExact:    `{"msg": "foo\\\"api_key\\\":\\\"***\\\"\""}`,
			wantNoSubstr: []string{"abc", "def"},
			checkJSON:    true,
		},
		{
			name:         "yaml_single_quoted_doubled_apostrophe",
			raw:          "password: 'it''s a secret'\nnext: ok",
			wantExact:    "password: '***'\nnext: ok",
			wantNoSubstr: []string{"secret"},
		},
		{
			name:         "json_embedded_kv_escaped_quotes_with_spaces",
			raw:          `{"msg": "password=\"secret with spaces\""}`,
			wantExact:    `{"msg": "password=\"***\""}`,
			wantNoSubstr: []string{"secret", "with", "spaces"},
			checkJSON:    true,
		},
		{
			name:         "json_embedded_kv_escaped_quotes_with_apostrophe",
			raw:          `{"msg": "password=\"it's-a-secret\""}`,
			wantExact:    `{"msg": "password=\"***\""}`,
			wantNoSubstr: []string{"it's", "a-secret"},
			checkJSON:    true,
		},
		{
			name:         "json_embedded_kv_colon_escaped_quote_mid",
			raw:          `{"msg": "password: \"abc\\\"def\""}`,
			wantExact:    `{"msg": "password: \"***\""}`,
			wantNoSubstr: []string{"abc", "def"},
			checkJSON:    true,
		},
		{
			name:         "json_bearer_escaped_backslash_prefix",
			raw:          `{"error":"Bearer \\\\tok123"}`,
			wantExact:    `{"error":"Bearer \\\\***"}`,
			wantNoSubstr: []string{"tok123"},
			checkJSON:    true,
		},
		{
			name:      "benign_empty_single_quoted_password_and_bearer",
			raw:       "password: ''",
			wantExact: "password: ''",
		},
		{
			name:      "benign_json_empty_single_quoted_bearer",
			raw:       `{"error":"Bearer ''"}`,
			wantExact: `{"error":"Bearer ''"}`,
			checkJSON: true,
		},
		{
			name:      "benign_json_backslash_only_bearer",
			raw:       `{"error":"Bearer \\\\"}`,
			wantExact: `{"error":"Bearer \\\\"}`,
			checkJSON: true,
		},
		// Embedded JSON, plain-text escaped KV, HTML preservation, YAML '', and multiline quote safety.
		{
			name:         "embedded_json_in_log_line",
			raw:          `upstream failed: {"password": "abc\"def"}`,
			wantExact:    `upstream failed: {"password": "***"}`,
			wantNoSubstr: []string{"abc", "def"},
		},
		{
			name:      "embedded_json_trailing_token_colon_safe",
			raw:       `upstream failed: {"msg": "missing token: ", "code": 401}`,
			wantExact: `upstream failed: {"msg": "missing token: ", "code": 401}`,
		},
		{
			name:         "plaintext_escaped_kv_1level",
			raw:          `foo\"password\":\"abc\\\"def\"`,
			wantExact:    `foo\"password\":\"***\"`,
			wantNoSubstr: []string{"abc", "def"},
		},
		{
			name:         "plaintext_escaped_kv_2level",
			raw:          `foo\\\"password\\\":\\\"abc\\\\\\\"def\\\"\"`,
			wantExact:    `foo\\\"password\\\":\\\"***\\\"\"`,
			wantNoSubstr: []string{"abc", "def"},
		},
		{
			name:         "json_preserves_html_characters",
			raw:          `{"msg": "<b>token=sec&ok=1</b>"}`,
			wantExact:    `{"msg": "<b>token=***&ok=1</b>"}`,
			wantNoSubstr: []string{"sec"},
			checkJSON:    true,
		},
		{
			name:      "yaml_single_quote_literal_apostrophe_redacted",
			raw:       `password: ''''`,
			wantExact: `password: '***'`,
		},
		{
			name:         "unclosed_multiline_quote_does_not_swallow_next_line",
			raw:          "note: \"unclosed\npassword: \"secret\"",
			wantExact:    "note: \"unclosed\npassword: \"***\"",
			wantNoSubstr: []string{"secret"},
		},
		// <secret_key>: Bearer <secret> and <secret_key>=Bearer <secret> cases.
		{
			name:         "plaintext_key_colon_bearer_secret",
			raw:          "access_token: Bearer secret123",
			wantExact:    "access_token: Bearer ***",
			wantNoSubstr: []string{"secret123"},
		},
		{
			name:         "plaintext_key_eq_bearer_secret",
			raw:          "token=Bearer secret123",
			wantExact:    "token=Bearer ***",
			wantNoSubstr: []string{"secret123"},
		},
		{
			name:         "plaintext_key_colon_bearer_quoted_secret",
			raw:          `secret: Bearer "my_jwt_secret"`,
			wantExact:    `secret: Bearer "***"`,
			wantNoSubstr: []string{"my_jwt_secret"},
		},
		{
			name:         "json_nested_key_colon_bearer_secret",
			raw:          `{"msg": "token: Bearer secret123"}`,
			wantExact:    `{"msg": "token: Bearer ***"}`,
			wantNoSubstr: []string{"secret123"},
			checkJSON:    true,
		},
		{
			name:      "plaintext_key_colon_bearer_empty_quoted",
			raw:       `token: Bearer ""`,
			wantExact: `token: Bearer ""`,
		},
		{
			name:      "plaintext_key_colon_bearer_empty_trailing_space",
			raw:       "token: Bearer ",
			wantExact: "token: Bearer ",
		},
		{
			name:      "json_nested_key_colon_bearer_empty_quoted",
			raw:       `{"msg": "token: Bearer \"\""}`,
			wantExact: `{"msg": "token: Bearer \"\""}`,
			checkJSON: true,
		},
		{
			name:      "json_nested_key_colon_bearer_empty_trailing_space",
			raw:       `{"msg": "token: Bearer "}`,
			wantExact: `{"msg": "token: Bearer "}`,
			checkJSON: true,
		},
		{
			name:         "standalone_github_tokens_and_url",
			raw:          "url=https://user:ghp_secret123@github.com/org/repo.git ghp=ghp_secret123 pat=github_pat_11ABCDEF0123456789_xyz123 other=gho_token123,ghu_token123,ghs_token123,ghr_token123",
			wantExact:    "url=https://user:***@github.com/org/repo.git ghp=ghp_*** pat=github_pat_*** other=gho_***,ghu_***,ghs_***,ghr_***",
			wantNoSubstr: []string{"ghp_secret123", "11ABCDEF0123456789_xyz123", "gho_token123", "ghu_token123", "ghs_token123", "ghr_token123"},
		},
		{
			name:         "standalone_gitlab_pat_and_benign_short",
			raw:          "gl=glpat-abcdef1234567890 gl2=glpat-1234_5678-abcd short=glpat-short embedded=my_glpat-12345678",
			wantExact:    "gl=glpat-*** gl2=glpat-*** short=glpat-short embedded=my_glpat-12345678",
			wantNoSubstr: []string{"abcdef1234567890", "1234_5678-abcd"},
		},
		{
			name:         "json_embedded_gitlab_pat",
			raw:          `{"note":"token glpat-abcdef1234567890 leaked"}`,
			wantExact:    `{"note":"token glpat-*** leaked"}`,
			wantNoSubstr: []string{"abcdef1234567890"},
			checkJSON:    true,
		},
		{
			name:         "pem_private_key_blocks_redacted_and_cert_preserved",
			raw:          "key1:\n-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEAsecretpembody\n-----END RSA PRIVATE KEY-----\ncert:\n-----BEGIN CERTIFICATE-----\nMIIBIjANBgkqhkiG9w0BAQEFAAOC\n-----END CERTIFICATE-----",
			wantExact:    "key1:\n[REDACTED_PRIVATE_KEY]\ncert:\n-----BEGIN CERTIFICATE-----\nMIIBIjANBgkqhkiG9w0BAQEFAAOC\n-----END CERTIFICATE-----",
			wantNoSubstr: []string{"MIIEpAIBAAKCAQEAsecretpembody"},
		},
		{
			name:         "pem_private_key_inside_kv_and_json",
			raw:          `{"pem":"-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEsecret\n-----END OPENSSH PRIVATE KEY-----","status":"ok"}`,
			wantExact:    `{"pem":"[REDACTED_PRIVATE_KEY]","status":"ok"}`,
			wantNoSubstr: []string{"b3BlbnNzaC1rZXktdjEsecret"},
			checkJSON:    true,
		},
		{
			name:         "pem_private_key_unquoted_secret_kv",
			raw:          "secret=-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIsecretkey\n-----END EC PRIVATE KEY----- next=ok",
			wantExact:    "secret=[REDACTED_PRIVATE_KEY] next=ok",
			wantNoSubstr: []string{"MHcCAQEEIsecretkey"},
		},
		{
			name:         "url_userinfo_secrets_and_benign_urls",
			raw:          "git=https://bot:superpass123@git.example.com/org/repo.git redis://:redispass@cache.internal:6379/0 postgres://admin:dbpass@db.internal:5432/app ok1=https://user@github.com/org/repo.git ok2=https://example.com:8443/path?email=a:b@c.com",
			wantExact:    "git=https://bot:***@git.example.com/org/repo.git redis://:***@cache.internal:6379/0 postgres://admin:***@db.internal:5432/app ok1=https://user@github.com/org/repo.git ok2=https://example.com:8443/path?email=a:b@c.com",
			wantNoSubstr: []string{"superpass123", "redispass", "dbpass"},
		},
		{
			name:         "json_embedded_url_userinfo_and_boundary_safety",
			raw:          `{"url":"https://bot:supersecret99@git.example.com/org/repo.git","note":"keep"}`,
			wantExact:    `{"url":"https://bot:***@git.example.com/org/repo.git","note":"keep"}`,
			wantNoSubstr: []string{"supersecret99"},
			checkJSON:    true,
		},
		{
			name:         "standalone_slack_and_aws_tokens",
			raw:          "slack1=xoxb-1234567890-abcdef slack2=xoxp-9876543210-zyxwvu aws=AKIAIOSFODNN7EXAMPLE",
			wantExact:    "slack1=xoxb-*** slack2=xoxp-*** aws=AKIA***",
			wantNoSubstr: []string{"1234567890-abcdef", "9876543210-zyxwvu", "AKIAIOSFODNN7EXAMPLE"},
		},
		{
			name:         "json_embedded_github_slack_aws_tokens",
			raw:          `{"note":"ghp_1234567890abcdef xoxb-12345678-abcd AKIA1234567890ABCDEF"}`,
			wantExact:    `{"note":"ghp_*** xoxb-*** AKIA***"}`,
			wantNoSubstr: []string{"1234567890abcdef", "12345678-abcd", "AKIA1234567890ABCDEF"},
			checkJSON:    true,
		},
		{
			name:      "benign_short_or_word_embedded_prefixes_preserved",
			raw:       "AKIA ghp_ github_pat_ xoxb- my_ghp_1234567890 AKIA12345678lower",
			wantExact: "AKIA ghp_ github_pat_ xoxb- my_ghp_1234567890 AKIA12345678lower",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.raw)
			if tc.checkJSON && !json.Valid([]byte(got)) {
				t.Fatalf("expected valid JSON after redaction, got %q", got)
			}
			if got != tc.wantExact {
				t.Fatalf("unexpected redaction output:\n got: %q\nwant: %q", got, tc.wantExact)
			}
			for _, leak := range tc.wantNoSubstr {
				if strings.Contains(got, leak) {
					t.Fatalf("expected secret %q to be redacted, got %q", leak, got)
				}
			}
		})
	}
}

func TestRedactSecretsRecursionDepthAndPathologicalBraces(t *testing.T) {
	// 20-level nested JSON-in-string must stay bounded at maxRedactDepth=16 without stack overflow.
	payload := `{"password":"deep_secret"}`
	for range 20 {
		b, err := json.Marshal(map[string]string{"nested": payload})
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		payload = string(b)
	}
	gotDeep := RedactSecrets(payload)
	if !json.Valid([]byte(gotDeep)) {
		t.Fatalf("expected valid JSON for 20-level nested payload, got %q", gotDeep)
	}
	if !strings.Contains(gotDeep, "deep_secret") {
		t.Fatalf("expected depth > maxRedactDepth (%d) inner secret to remain bounded/unwalked, got %q", maxRedactDepth, gotDeep)
	}

	// 16-level nested JSON-in-string within depth limit IS redacted.
	withinDepth := `{"password":"within_secret"}`
	for range 10 {
		b, err := json.Marshal(map[string]string{"nested": withinDepth})
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		withinDepth = string(b)
	}
	gotWithin := RedactSecrets(withinDepth)
	if !json.Valid([]byte(gotWithin)) || strings.Contains(gotWithin, "within_secret") {
		t.Fatalf("expected depth <= maxRedactDepth secret to be redacted cleanly, got %q", gotWithin)
	}

	// Pathological 10,000 unclosed braces must finish in linear time and still redact trailing secret.
	pathological := strings.Repeat("{", 10000) + " token=abc123"
	gotPath := RedactSecrets(pathological)
	if strings.Contains(gotPath, "abc123") || !strings.HasSuffix(gotPath, " token=***") {
		t.Fatalf("expected trailing secret redacted after pathological braces, got suffix %q", gotPath[max(0, len(gotPath)-32):])
	}

	// Pathological 10,000 repeated unclosed JSON spans after secret keys must finish in linear O(N) time (< 500ms) and scrub trailing secrets.
	pathologicalCases := []struct {
		name  string
		input string
	}{
		{
			name:  "10k_token_colon_unclosed_json",
			input: strings.Repeat(`token: {"a":`, 10000) + " password=secret123",
		},
		{
			name:  "10k_quoted_token_colon_unclosed_json",
			input: strings.Repeat(`"token": {"a":1, `, 10000) + " password=secret123",
		},
		{
			name:  "50k_scheme_prefix_before_url_sep",
			input: strings.Repeat("a", 50000) + "://example.com/path password=secret123",
		},
	}
	for _, tc := range pathologicalCases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			got := RedactSecrets(tc.input)
			elapsed := time.Since(start)
			if elapsed >= 500*time.Millisecond {
				t.Fatalf("expected linear-time redaction (<500ms), %s took %v", tc.name, elapsed)
			}
			if strings.Contains(got, "secret123") || !strings.HasSuffix(got, " password=***") {
				t.Fatalf("expected trailing secret redacted for %s, got suffix %q", tc.name, got[max(0, len(got)-32):])
			}
		})
	}
}

func TestRequestIDPropagation(t *testing.T) {
	ctx, id := EnsureRequestID(context.Background(), "cli")
	if !strings.HasPrefix(id, "cli-") {
		t.Fatalf("expected prefix cli-, got %q", id)
	}
	if got := RequestIDFromContext(ctx); got != id {
		t.Fatalf("expected %q from ctx, got %q", id, got)
	}
	ctx2, id2 := EnsureRequestID(ctx, "other")
	if id2 != id || RequestIDFromContext(ctx2) != id {
		t.Fatalf("expected EnsureRequestID to reuse %q, got %q", id, id2)
	}
}
