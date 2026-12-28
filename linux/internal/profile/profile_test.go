package profile

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestImportsAndRoundTripsProfiles(t *testing.T) {
	p, err := Parse("hy2://secret%40%2B%3A%2F@vpn.example.com:46219?obfs=salamander&obfs-password=obfs-secret&sni=vpn.example.com#Personal%20server")
	if err != nil {
		t.Fatal(err)
	}
	expected := Profile{Name: "Personal server", Server: "vpn.example.com", Port: 46219, Password: "secret@+:/", ObfsPassword: "obfs-secret", ServerName: "vpn.example.com"}
	if p != expected {
		t.Fatalf("unexpected imported profile: %#v", p)
	}
	for _, original := range []Profile{
		{Name: "My profile", Server: "vpn.example.com", Port: 443, Password: "secret", ServerName: "vpn.example.com"},
		{Name: "Мой сервер", Server: "vpn.example.com", Port: 46219, Password: "secret@+:/", ObfsPassword: "obfs-secret", ServerName: "tls.example.com", Certificate: certificate},
	} {
		data, err := original.ToJSON()
		if err != nil {
			t.Fatal(err)
		}
		for _, input := range []string{string(data), original.ExportLink()} {
			got, err := Parse(input)
			if err != nil || got != original {
				t.Fatalf("profile round trip failed: %v", err)
			}
		}
		encoded := strings.TrimPrefix(original.ExportLink(), "wayveil://profile?data=")
		if strings.ContainsAny(encoded, "=+/") {
			t.Fatal("export contains padding or non-URL base64")
		}
	}
	fixed := Profile{Name: "My profile", Server: "vpn.example.com", Port: 443, Password: "secret", ServerName: "vpn.example.com"}
	const androidLink = "wayveil://profile?data=eyJ2ZXJzaW9uIjoxLCJuYW1lIjoiTXkgcHJvZmlsZSIsInNlcnZlciI6InZwbi5leGFtcGxlLmNvbSIsInNlcnZlcl9wb3J0Ijo0NDMsInBhc3N3b3JkIjoic2VjcmV0Iiwib2Jmc19wYXNzd29yZCI6IiIsInNlcnZlcl9uYW1lIjoidnBuLmV4YW1wbGUuY29tIiwiY2VydGlmaWNhdGUiOiIifQ"
	if fixed.ExportLink() != androidLink {
		t.Fatal("export differs from the Android/iOS fixed link")
	}
	for _, input := range []string{`{"server":"vpn.example.com","password":"secret"}`, "hysteria2://secret@vpn.example.com?insecure=false", "hy2://secret@vpn.example.com?insecure=0"} {
		got, err := Parse(input)
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != "vpn.example.com" || got.Port != 443 || got.ServerName != "vpn.example.com" {
			t.Fatalf("wrong defaults: %#v", got)
		}
	}
	got, err := Parse("hy2://user:p+ass@[2001:db8::1]:8443?sni=example.com&obfs=salamander&obfs-password=mask+word#A+B")
	if err != nil || got.Server != "2001:db8::1" || got.Password != "user:p+ass" || got.ObfsPassword != "mask+word" || got.Name != "A+B" {
		t.Fatalf("literal plus or IPv6 changed: %v", err)
	}
	got, err = Parse("hy2://secret@[fe80::1%25eth0]")
	if err != nil || got.Server != "fe80::1%25eth0" {
		t.Fatalf("encoded IPv6 scope changed: %v", err)
	}
}

func TestRejectsUnsupportedAndMalformedProfilesWithoutSecrets(t *testing.T) {
	for _, query := range []string{"?insecure=1", "?pinSHA256=deadbeef", "?obfs=gecko", "?obfs=salamander", "?obfs-password=orphan", "?obfs=salamander&obfs-password=%20", "?unsupported=1"} {
		if _, err := Parse("hy2://password@vpn.example.com" + query); err == nil {
			t.Errorf("accepted unsupported options %q", query)
		}
	}
	for _, input := range []string{
		`{"server":"vpn.example.com","password":"secret","outbounds":[]}`,
		`{"version":2,"server":"vpn.example.com","password":"secret"}`,
		`{"server":"vpn.example.com","password":"secret","certificate":"-----BEGIN CERTIFICATE-----\nbad\n-----END CERTIFICATE-----"}`,
		`{"server":"vpn.example.com","password":"secret","server_port":0}`,
		`{"server":"vpn.example.com","password":"secret","server_port":65536}`,
		`{"server":"vpn.example.com","password":"secret","server_port":443.5}`,
		`{"server":"vpn.example.com","password":"secret","name":" "}`,
		`{"server":"bad server","password":"secret"}`,
		`{"server":"vpn.example.com","password":"secret","server_name":"bad/server"}`,
		`{"server":"vpn.example.com","password":" "}`,
		"hy2://password@vpn.example.com:443,8443",
		"hy2://password@bad_host",
		"hy2://password@relay.2lab",
		"hy2://@vpn.example.com",
		"wayveil://unknown?data=e30",
		"wayveil://profile?data=invalid",
	} {
		if _, err := Parse(input); err == nil {
			t.Errorf("accepted invalid profile %q", input)
		}
	}
	secret := "do-not-include-this-in-errors"
	_, err := Parse(`{"server":"vpn.example.com","password":"` + secret + `","server_port":0}`)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("profile error exposes credentials")
	}
	if _, err := Parse(strings.Repeat("x", MaximumLength+1)); err != ErrTooLarge {
		t.Fatal("oversized profile accepted")
	}
	if _, err := Parse(`{"server":"vpn.example.com","password":"secret","name":"` + strings.Repeat("x", 81) + `"}`); err == nil {
		t.Fatal("oversized name accepted")
	}
	p, err := Parse(`{"server":"vpn.example.com","password":"secret"}`)
	if err != nil {
		t.Fatal(err)
	}
	data, err := p.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || len(fields) != 8 || string(fields["version"]) != "1" {
		t.Fatal("core profile JSON omitted fields")
	}
}

const certificate = `-----BEGIN CERTIFICATE-----
MIIDXDCCAkSgAwIBAgIUfWyapFXz/KJyvMfPbZ11jrQHnGUwDQYJKoZIhvcNAQEL
BQAwQDEYMBYGA1UEAwwPdnBuLmV4YW1wbGUuY29tMSQwIgYDVQQKDBtXYXl2ZWls
IFByb2ZpbGUgRXhwb3J0IFRlc3QwHhcNMjYxMDI5MjIzNjEwWhcNMzYxMDI2MjIz
NjEwWjBAMRgwFgYDVQQDDA92cG4uZXhhbXBsZS5jb20xJDAiBgNVBAoMG1dheXZl
aWwgUHJvZmlsZSBFeHBvcnQgVGVzdDCCASIwDQYJKoZIhvcNAQEBBQADggEPADCC
AQoCggEBAMc1Ux/OX4hTevsBafx6OKAYLc78LdyXlnIuy1+tFryCVc862B8xe5O4
9lG4ZBr1mqt9ml1YHPfGLbPF02zM+8K0mfV5PYL0dqX+l1AHpKif1fnzoYofqriV
xJfSX0vyaEAZeQTSRcNkO4X3cTIHhJX7Am6FzwTsWIHCSFTWHFsennHWdWgldn32
rlmNPXvXdYqKmUJXq18yno0RNPSmWueRLhcdKX4ekH5ak8/HplIVnoLNqWxevtDW
Nz5mwK6Wv5PG5SXELTsshrSp0/+Ecixmw1v0j3LMSQVP4LOSk6F3u6ybSrwout2e
lMB5KcEJI20j4MdK8EZrw2O0koxbnCECAwEAAaNOMEwwHQYDVR0OBBYEFOj+sUDF
KaRcDBiVoUJWUFqE2toJMA8GA1UdEwEB/wQFMAMBAf8wGgYDVR0RBBMwEYIPdnBu
LmV4YW1wbGUuY29tMA0GCSqGSIb3DQEBCwUAA4IBAQA96vunWm2lYQS2Q9DZk9qR
JZ0/NgzPNJxCYSZ5ikh7AKpRJ5sDR0fLd/gkQ2wzSGvGYBJYimU0AaUnFvvDiFFP
gz5qkCy1j95l4PXqPr0IXABODJqknlin+jzVJPq+clXFYgo+Z+bOIN6zWgW1vDwH
lexquLnX93cz3iIKOTzS426f9lgpsyFyDUe8jouc1YeQQ9WjMOb3nCd2bjyfleB0
f9H0KJjaDdTTK28Y0NwE8zYgYJRjc9ABexT8AlyJbEK+EV36z9JYjsVI4RxCPmRN
9560sshhaZKGSX0HBTY0QyvQZuu2+tfDjmsIOTny7UXgUQw8qmg1qcgxdyUaPH7n
-----END CERTIFICATE-----`
