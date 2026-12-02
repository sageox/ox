package main

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/api"
)

// TestCloudDoctorUnavailableDetail_Wording pins the warning for each way the
// cloud doctor call can fail, on the pure function so it runs in every tier.
//
// Failure prevented: a failure text that sent an online user after a network
// fault, hid the `ox login` hint behind a body-read error, told a user with a
// bad endpoint setting to wait for the network, or printed a raw control
// sequence that a hostile TLS peer put in its certificate.
func TestCloudDoctorUnavailableDetail_Wording(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantContains []string
		wantOmits    []string
	}{
		{
			name:         "401 as the client returns it (status, no error) points at login",
			err:          &api.DoctorRequestError{Status: 401},
			wantContains: []string{"HTTP 401", "ox login"},
			wantOmits:    []string{"could not read", "offline", "permission"},
		},
		{
			name:         "401 keeps the login hint even when a read error rides along",
			err:          &api.DoctorRequestError{Status: 401, Err: errors.New("unexpected EOF")},
			wantContains: []string{"HTTP 401", "ox login"},
			wantOmits:    []string{"could not read", "offline"},
		},
		{
			name:         "403 is a permission problem, not a missing login",
			err:          &api.DoctorRequestError{Status: 403},
			wantContains: []string{"HTTP 403", "permission"},
			wantOmits:    []string{"ox login", "offline"},
		},
		{
			name:         "a successful status with a bad body says the response was unreadable",
			err:          &api.DoctorRequestError{Status: 200, Err: errors.New("invalid character")},
			wantContains: []string{"could not read", "HTTP 200"},
			wantOmits:    []string{"offline"},
		},
		{
			name:         "a request that could not be built blames the endpoint, not the network",
			err:          &api.DoctorRequestError{BadRequest: true, Err: errors.New(`parse "https://bad%zz": invalid URL escape "%zz"`)},
			wantContains: []string{"SAGEOX_ENDPOINT"},
			wantOmits:    []string{"offline", "network is back"},
		},
		{
			name:         "no response is offline",
			err:          &api.DoctorRequestError{Err: &url.Error{Op: "Get", URL: "https://x", Err: errors.New("dial tcp: connection refused")}},
			wantContains: []string{"offline", "connection refused"},
			wantOmits:    []string{"https://x"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cloudDoctorUnavailableDetail(tt.err)
			for _, want := range tt.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("detail %q should contain %q", got, want)
				}
			}
			for _, omit := range tt.wantOmits {
				if strings.Contains(got, omit) {
					t.Errorf("detail %q must not contain %q", got, omit)
				}
			}
		})
	}
}

// TestCloudDoctorUnavailableDetail_StripsTerminalControls pins that text a
// remote peer controls never reaches the terminal as a control sequence.
//
// Failure prevented: Go's TLS hostname-mismatch error repeats the certificate's
// names verbatim. A hostile peer put an escape sequence in one, and doctor
// printed it, which can rewrite the terminal title or screen.
func TestCloudDoctorUnavailableDetail_StripsTerminalControls(t *testing.T) {
	hostile := "x509: certificate is valid for \x1b]0;pwned\x07evil.example, not sageox.ai\x1b[2J"

	for name, err := range map[string]error{
		"offline cause":   &api.DoctorRequestError{Err: errors.New(hostile)},
		"unreadable body": &api.DoctorRequestError{Status: 200, Err: errors.New(hostile)},
		"bad request":     &api.DoctorRequestError{BadRequest: true, Err: errors.New(hostile)},
	} {
		t.Run(name, func(t *testing.T) {
			got := cloudDoctorUnavailableDetail(err)
			if strings.ContainsAny(got, "\x1b\x07") {
				t.Errorf("detail %q contains a terminal control character", got)
			}
			if !strings.Contains(got, "evil.example") {
				t.Errorf("detail %q should still show the readable cause", got)
			}
		})
	}
}
