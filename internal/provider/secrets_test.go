// SPDX-License-Identifier: MIT

package provider

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
)

// asProvider makes the test binary a provider plugin. Then Terraform starts it
// as it starts the release binary: a new process for each command, with its
// own log.
const asProvider = "BIGIPCONTROL_TEST_AS_PROVIDER"

func TestMain(m *testing.M) {
	if os.Getenv(asProvider) == "" {
		os.Exit(m.Run())
	}
	err := providerserver.Serve(context.Background(), New,
		providerserver.ServeOpts{Address: "registry.terraform.io/bitwisecook/bigip-control"})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// commandLine is one Terraform working folder with a provider process, a
// device and secrets that must not leave the environment.
type commandLine struct {
	t         *testing.T
	folder    string
	journal   string
	terraform string
	env       []string
	secrets   []string
	// planRefused says that there is no saved plan to search.
	planRefused bool
}

func newCommandLine(t *testing.T, device http.HandlerFunc, secrets map[string]string, resource string) *commandLine {
	t.Helper()
	terraform := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if terraform == "" {
		found, err := exec.LookPath("terraform")
		if err != nil {
			t.Skip("needs the terraform command")
		}
		terraform = found
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(out http.ResponseWriter, request *http.Request) {
		out.Header().Set("Content-Type", "application/json; charset=UTF-8")
		device(out, request)
	}))
	authority, certificate := privateAuthority(t)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	line := &commandLine{t: t, folder: t.TempDir(), journal: t.TempDir(), terraform: terraform}
	line.write("ca.pem", authority)

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	plugins := t.TempDir()
	if err := os.Symlink(self, filepath.Join(plugins, "terraform-provider-bigip-control")); err != nil {
		t.Fatal(err)
	}
	line.write("terraform.rc", fmt.Sprintf(`provider_installation {
  dev_overrides { "bitwisecook/bigip-control" = %q }
  direct {}
}`, plugins))
	line.write("main.tf", fmt.Sprintf(`
terraform {
  required_providers {
    bigipcontrol = { source = "bitwisecook/bigip-control" }
  }
}
provider "bigipcontrol" {
  endpoint  = %q
  authority = "edge"
  username  = "automation"
  journal   = %q
  ca_file   = "ca.pem"
}
%s`, server.Listener.Addr().String(), line.journal, resource))
	line.env = append(os.Environ(), asProvider+"=1", "TF_LOG=TRACE", "TF_IN_AUTOMATION=1",
		"CHECKPOINT_DISABLE=1", "TF_CLI_CONFIG_FILE="+filepath.Join(line.folder, "terraform.rc"))
	for name, value := range secrets {
		line.env = append(line.env, name+"="+value)
		line.secrets = append(line.secrets, value)
	}
	return line
}

// privateAuthority makes a certificate authority, and a certificate from it for
// a loopback device.
func privateAuthority(t *testing.T) (string, tls.Certificate) {
	t.Helper()
	made := func(template, parent *x509.Certificate, public any, signer any) []byte {
		template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
		der, err := x509.CreateCertificate(rand.Reader, template, parent, public, signer)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	newKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	signer, key := newKey(), newKey()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test authority"},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	rootDER := made(root, root, signer.Public(), signer)
	leafDER := made(&x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "test device"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, root, key.Public(), signer)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})),
		tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: key}
}

func (line *commandLine) write(name, body string) {
	line.t.Helper()
	if err := os.WriteFile(filepath.Join(line.folder, name), []byte(body), 0o600); err != nil {
		line.t.Fatal(err)
	}
}

// run runs one command and checks its output, its errors and its trace log.
func (line *commandLine) run(succeeds bool, args ...string) string {
	line.t.Helper()
	command := exec.Command(line.terraform, args...)
	command.Dir, command.Env = line.folder, line.env
	output, err := command.CombinedOutput()
	if (err == nil) != succeeds {
		line.t.Fatalf("terraform %s: %v\n%s", args[0], err, withoutTrace(output))
	}
	line.search("the output of terraform "+strings.Join(args, " "), output)
	return string(output)
}

func withoutTrace(output []byte) string {
	var kept []string
	for text := range strings.Lines(string(output)) {
		if !strings.Contains(text, "[TRACE]") && !strings.Contains(text, "[DEBUG]") && !strings.Contains(text, "[INFO]") {
			kept = append(kept, text)
		}
	}
	return strings.Join(kept, "")
}

func (line *commandLine) search(place string, content []byte) {
	line.t.Helper()
	for _, form := range leaks(content, line.secrets) {
		line.t.Errorf("%s has a secret (%s)", place, form)
	}
}

// leaks names the forms in which the content has one of the secrets.
func leaks(content []byte, secrets []string) []string {
	var found []string
	for _, value := range secrets {
		quoted, _ := json.Marshal(value)
		for form, text := range map[string]string{
			"plain": value, "quoted": strings.Trim(string(quoted), `"`),
			"base64":     base64.StdEncoding.EncodeToString([]byte(value)),
			"basic auth": base64.StdEncoding.EncodeToString([]byte("automation:" + value)),
		} {
			if bytes.Contains(content, []byte(text)) {
				found = append(found, form)
			}
		}
	}
	return found
}

func TestTheSecretSearchFindsEachForm(t *testing.T) {
	secrets := []string{`{"a":"canary"}`}
	for _, content := range []string{
		`x {"a":"canary"} x`, `"x {\"a\":\"canary\"} x"`, "eyJhIjoiY2FuYXJ5In0=",
		base64.StdEncoding.EncodeToString([]byte(`automation:{"a":"canary"}`)),
	} {
		if len(leaks([]byte(content), secrets)) == 0 {
			t.Errorf("no secret found in %s", content)
		}
	}
	if found := leaks([]byte(`{"a":"other"}`), secrets); found != nil {
		t.Errorf("found %v in other content", found)
	}
}

// searchFiles reads the state, the plan with its entries, and the journal.
func (line *commandLine) searchFiles() {
	line.t.Helper()
	files := 0
	for _, folder := range []string{line.folder, line.journal} {
		err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files++
			line.search(filepath.Base(path), content)
			archive, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
			if err != nil {
				return nil
			}
			for _, member := range archive.File {
				opened, err := member.Open()
				if err != nil {
					return err
				}
				inner, err := io.ReadAll(opened)
				opened.Close()
				if err != nil {
					return err
				}
				line.search(filepath.Base(path)+"/"+member.Name, inner)
			}
			return nil
		})
		if err != nil {
			line.t.Fatal(err)
		}
	}
	want := 4
	if line.planRefused {
		want--
	}
	if files < want {
		line.t.Fatalf("searched only %d files", files)
	}
}

const versionReply = `{"entries":{"version":{"nestedStats":{"entries":{
	"Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}}}}}}`

// A password change loses its reply. Another process finds the run in the
// journal and sends nothing. No password is in anything that Terraform keeps
// or prints, also when the device repeats it in an error.
func TestNoPasswordLeavesTheProviderProcess(t *testing.T) {
	const expired, replacement, management = "canary-expired-7Qx", "canary-replacement-9Zk", "canary-management-4Wp"
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused=%v", refused), func(t *testing.T) {
			var changes atomic.Int32
			device := func(out http.ResponseWriter, request *http.Request) {
				_, password, _ := request.BasicAuth()
				switch {
				case request.Method == "GET" && request.URL.Path == "/mgmt/tm/sys/version":
					if !refused && changes.Load() != 0 && password == replacement {
						fmt.Fprint(out, versionReply)
						return
					}
					out.WriteHeader(401)
					fmt.Fprint(out, `{"code":401,"message":"Authentication failed: Password expired. Update password via /mgmt/shared/authz/users."}`)
				case request.Method == "PATCH" && request.URL.Path == "/mgmt/shared/authz/users/automation":
					changes.Add(1)
					if refused {
						out.WriteHeader(400)
						fmt.Fprintf(out, `{"code":400,"message":"%s cannot replace %s"}`, replacement, expired)
						return
					}
					panic(http.ErrAbortHandler)
				default:
					out.WriteHeader(500)
				}
			}
			line := newCommandLine(t, device, map[string]string{
				"EDGE_OLD": expired, "EDGE_NEW": replacement, "BIGIP_PASSWORD": management,
			}, `
resource "bigipcontrol_onboarding" "password" {
  name                = "edge-password"
  engine              = "first_contact"
  bootstrap_env       = "EDGE_OLD"
  replacement_env     = "EDGE_NEW"
  password_version    = "v1"
  accept_irreversible = true
}`)
			line.run(true, "plan", "-out=reviewed.tfplan")
			line.run(true, "show", "-json", "reviewed.tfplan")
			line.run(false, "apply", "reviewed.tfplan")
			line.searchFiles()
			if !refused {
				line.run(true, "apply", "-auto-approve")
				line.run(true, "show", "-json")
				line.run(true, "plan", "-detailed-exitcode")
			}
			line.searchFiles()
			if got := changes.Load(); got != 1 {
				t.Fatalf("the device got %d password changes, want 1", got)
			}
		})
	}
}

// shellReplies are the tmsh reads before a write is qualified.
var shellReplies = map[string]string{
	"show sys version": "Sys::Version\nMain Package\n  Product     BIG-IP\n  Version     21.1.0.4\n  Build       0.0.3\n",
	"list auth user automation": "auth user automation {\n    partition-access {\n        all-partitions {\n            role admin\n" +
		"        }\n    }\n    shell bash\n}\n",
}

// A classic iApp takes protected parameters. Without a record the
// plan refuses the write, and with the fixture library the apply sends it. The parameters, the management password and the session
// token are in no file, log or error.
func TestNoProtectedParameterLeavesTheProviderProcess(t *testing.T) {
	const parameter, management, token = "canary-parameter-3Hn", "canary-management-4Wp", "CANARYTOKEN8RB"
	document := fmt.Sprintf(`{"variables":[{"name":"secret","value":%q}]}`, parameter)
	var writes, logins atomic.Int32
	device := func(out http.ResponseWriter, request *http.Request) {
		if request.Method == "POST" && request.URL.Path == "/mgmt/shared/authn/login" {
			var login struct{ Username, Password string }
			if json.NewDecoder(request.Body).Decode(&login) != nil || login.Username != "automation" || login.Password != management {
				out.WriteHeader(401)
				return
			}
			logins.Add(1)
			fmt.Fprintf(out, `{"token":{"token":%q,"timeout":1200,"kind":"shared:authz:tokens:authtokenitemstate"}}`, token)
			return
		}
		if request.Header.Get("X-F5-Auth-Token") != token {
			out.WriteHeader(401)
			return
		}
		if request.Method == "POST" && request.URL.Path == "/mgmt/tm/util/bash" {
			command, _ := io.ReadAll(request.Body)
			for query, answer := range shellReplies {
				if bytes.Contains(command, []byte(query)) {
					reply, _ := json.Marshal(map[string]string{
						"kind": "tm:util:bash:runstate", "commandResult": answer + "\n__bigip_shell_status=0\n",
					})
					out.Write(reply)
					return
				}
			}
		}
		if request.Method != "GET" {
			writes.Add(1)
		}
		switch request.URL.Path {
		case "/mgmt/tm/sys/version":
			fmt.Fprint(out, versionReply)
		case "/mgmt/tm/sys/folder/~P":
			fmt.Fprint(out, `{"fullPath":"/P"}`)
		case "/mgmt/tm/auth/user/automation":
			fmt.Fprint(out, `{"kind":"tm:auth:user:userstate","name":"automation","fullPath":"automation","shell":"bash",
				"partitionAccess":[{"name":"all-partitions","role":"admin"}]}`)
		default:
			out.WriteHeader(404)
			fmt.Fprint(out, `{"code":404}`)
		}
	}
	line := newCommandLine(t, device, map[string]string{"SHOP": document, "BIGIP_PASSWORD": management}, `
resource "bigipcontrol_workload" "shop" {
  name                = "shop"
  engine              = "iapp"
  owner               = "payments"
  accept_irreversible = true
  iapp = {
    name               = "/P/shop"
    template           = "/P/web"
    generation         = 5
    parameters_env     = "SHOP"
    parameters_version = "r1"
  }
}`)
	line.secrets = append(line.secrets, parameter, token)
	line.planRefused = !syntheticRecords
	if syntheticRecords {
		line.run(true, "plan", "-out=reviewed.tfplan")
		line.run(true, "show", "-json", "reviewed.tfplan")
		line.run(false, "apply", "reviewed.tfplan") // The device has no such template.
	} else if output := line.run(false, "plan"); !strings.Contains(output, "no capability record") {
		t.Fatalf("want a capability refusal, got\n%s", withoutTrace([]byte(output)))
	}
	line.searchFiles()
	if !syntheticRecords && writes.Load() != 0 || logins.Load() == 0 {
		t.Fatalf("writes = %d, logins with the management password = %d", writes.Load(), logins.Load())
	}
}
