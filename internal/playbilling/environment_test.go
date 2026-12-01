package playbilling

import (
	"encoding/base64"
	"testing"
)

func TestCredentialFromBase64Setting(t *testing.T) {
	t.Setenv("PLAY_BILLING_SERVICE_ACCOUNT_JSON_B64", base64.StdEncoding.EncodeToString([]byte(`{"type":"service_account"}`)))
	raw, err := credentialBytes()
	if err != nil || string(raw) != `{"type":"service_account"}` {
		t.Fatal(string(raw), err)
	}
	t.Setenv("PLAY_BILLING_SERVICE_ACCOUNT_JSON_B64", "not base64!")
	if _, err := credentialBytes(); err == nil {
		t.Fatal("bad base64 must be rejected")
	}
	t.Setenv("PLAY_BILLING_SERVICE_ACCOUNT_JSON_B64", "")
	t.Setenv("PLAY_BILLING_SERVICE_ACCOUNT_FILE", "/nonexistent/key.json")
	if _, err := credentialBytes(); err == nil {
		t.Fatal("missing file must be rejected")
	}
}
