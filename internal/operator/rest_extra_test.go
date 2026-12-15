package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ang-ee/angee-operator/api"
	"github.com/ang-ee/angee-operator/internal/platformclient"
	"github.com/ang-ee/angee-operator/internal/service"
)

type startRecorder struct {
	service.API
	calls [][]string
}

func (p *startRecorder) ServiceStart(_ context.Context, names []string) error {
	p.calls = append(p.calls, names)
	return nil
}

func TestRemoteServiceStartPreflightsAsOneRequest(t *testing.T) {
	s, err := NewServer(Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	recorder := &startRecorder{}
	s.platform = recorder
	server := httptest.NewServer(s.server.Handler)
	defer server.Close()
	client := platformclient.New(server.URL)
	names := []string{"db", "worker"}
	if err := client.ServiceStart(t.Context(), names); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(recorder.calls, [][]string{names}) {
		t.Fatalf("ServiceStart calls = %v, want one batch in order", recorder.calls)
	}
}

// TestRESTParityEndpointsRequireBearerToken proves every REST endpoint
// added for GraphQL parity is auth()-wrapped. Each entry hits a configured
// operator without the bearer header and expects 401.
func TestRESTParityEndpointsRequireBearerToken(t *testing.T) {
	root := t.TempDir()
	writeTestStack(t, root, `version: 1
kind: stack
name: test
`)
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000, Token: "secret-token"})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	t.Cleanup(server.Close)

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/gitops/topology", ""},
		{http.MethodPost, "/services/start", `{"services":["db","worker"]}`},
		{http.MethodGet, "/sources/x/diff", ""},
		{http.MethodPost, "/workspaces/preflight", `{"template":"workspaces/dev-pr"}`},
		{http.MethodPost, "/workspaces/x/sources/y/fetch", ""},
		{http.MethodPost, "/workspaces/x/sources/y/pull", ""},
		{http.MethodPost, "/workspaces/x/sources/y/push", `{}`},
		{http.MethodGet, "/workspaces/x/sources/y/diff", ""},
		{http.MethodPost, "/workspaces/x/sources/y/merge", `{"ref":"main"}`},
		{http.MethodPost, "/workspaces/x/sources/y/rebase", `{"ref":"main"}`},
		{http.MethodPost, "/workspaces/x/sources/y/merge-abort", ""},
		{http.MethodPost, "/workspaces/x/sources/y/rebase-abort", ""},
		{http.MethodPost, "/workspaces/x/sources/y/rebase-continue", ""},
		{http.MethodPost, "/workspaces/x/sources/y/publish", `{"remote":"origin"}`},
		{http.MethodPost, "/workspaces/x/sources/y/migrate", `{"to":"jj"}`},
		{http.MethodPost, "/workspaces/x/repair", ""},
		{http.MethodGet, "/stack/template-inputs", ""},
		{http.MethodGet, "/workspaces/x/template-inputs", ""},
		{http.MethodGet, "/services/x/template-inputs", ""},
		{http.MethodGet, "/templates", ""},
		{http.MethodGet, "/templates/workspaces/dev-pr", ""},
		{http.MethodPost, "/tokens/mint", `{"actor":"u","ttl":"1h"}`},
		{http.MethodPost, "/tokens/route", `{"actor":"u","service":"x","ttl":"1h"}`},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			var body *bytes.Reader
			if tc.body == "" {
				body = bytes.NewReader(nil)
			} else {
				body = bytes.NewReader([]byte(tc.body))
			}
			req := httptest.NewRequest(tc.method, tc.path, body)
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			// no Authorization header
			rr := httptest.NewRecorder()
			server.server.Handler.ServeHTTP(rr, req)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401: %s", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestRESTGitOpsTopology(t *testing.T) {
	root := t.TempDir()
	writeTestStack(t, root, `version: 1
kind: stack
name: test
`)
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	t.Cleanup(server.Close)

	resp := doREST[api.GitOpsTopologyResponse](t, server, http.MethodGet, "/gitops/topology", nil)
	if resp.Name != "test" {
		t.Fatalf("topology.name = %q, want test", resp.Name)
	}
	if len(resp.Sources) != 0 || len(resp.Workspaces) != 0 {
		t.Fatalf("topology not empty: %#v", resp)
	}
}

func TestRESTWorkspacePreflightFlagsMissingRequired(t *testing.T) {
	root := t.TempDir()
	writeTestStack(t, root, `version: 1
kind: stack
name: test
`)
	templateRoot := filepath.Join(root, ".templates", "workspaces", "dev-pr")
	if err := os.MkdirAll(filepath.Join(templateRoot, "template"), 0o755); err != nil {
		t.Fatalf("MkdirAll(template) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(templateRoot, "copier.yml"), []byte(`_subdirectory: template
_angee:
  kind: workspace
  name: dev-pr
  inputs:
    topic:
      required: true
`), 0o644); err != nil {
		t.Fatalf("WriteFile(copier.yml) error = %v", err)
	}
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	t.Cleanup(server.Close)

	body := []byte(`{"template":"workspaces/dev-pr"}`)
	resp := doREST[api.WorkspaceCreatePreflightResponse](t, server, http.MethodPost, "/workspaces/preflight", body)
	if resp.OK {
		t.Fatalf("preflight OK = true, want false (topic is required)")
	}
	if len(resp.MissingRequired) != 1 || resp.MissingRequired[0] != "topic" {
		t.Fatalf("MissingRequired = %v, want [topic]", resp.MissingRequired)
	}
}

func TestRESTTemplatesAndTemplateRef(t *testing.T) {
	root := t.TempDir()
	writeTestStack(t, root, `version: 1
kind: stack
name: test
`)
	templateRoot := filepath.Join(root, ".templates", "workspaces", "dev-pr")
	if err := os.MkdirAll(filepath.Join(templateRoot, "template"), 0o755); err != nil {
		t.Fatalf("MkdirAll(template) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(templateRoot, "copier.yml"), []byte(introspectionCopierYAML), 0o644); err != nil {
		t.Fatalf("WriteFile(copier.yml) error = %v", err)
	}
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	t.Cleanup(server.Close)

	list := doREST[api.TemplateListResponse](t, server, http.MethodGet, "/templates", nil)
	if len(list.Nodes) != 1 || list.Nodes[0].Ref != "workspaces/dev-pr" {
		t.Fatalf("templates list = %+v, want one workspaces/dev-pr", list)
	}
	desc := doREST[api.TemplateDescriptor](t, server, http.MethodGet, "/templates/workspaces/dev-pr", nil)
	if desc.Kind != "workspace" || desc.Name != "dev-pr" {
		t.Fatalf("template descriptor = %+v, want workspace dev-pr", desc)
	}
	assertTemplateIntrospectionInputs(t, desc.Inputs)
	assertTemplateIntrospectionInputs(t, list.Nodes[0].Inputs)
}

const introspectionCopierYAML = `_subdirectory: template
_angee:
  kind: workspace
  name: dev-pr
  inputs:
    topic:
      required: true
runtime_mode:
  type: str
  default: process
  help: Choose how services run.
  placeholder: Select a runtime
  choices:
    Local processes: process
    Docker containers: docker
  multiselect: true
  when: false
api_key:
  type: str
  help: API authentication key.
  secret: true
  validator: "{{ 'required' if not api_key else '' }}"
profile:
  type: str
  choices: "{{ available_profiles }}"
  when: "{{ runtime_mode == 'docker' }}"
`

func assertTemplateIntrospectionInputs(t *testing.T, inputs []api.TemplateInputDescriptor) {
	t.Helper()
	want := []api.TemplateInputDescriptor{
		{
			Name: "runtime_mode", Type: "str", Default: "process", Question: true, Order: 0,
			Help: "Choose how services run.", Placeholder: "Select a runtime", Multiselect: true, When: "false",
			Choices: []api.TemplateInputChoice{
				{Value: "process", Label: "Local processes"},
				{Value: "docker", Label: "Docker containers"},
			},
		},
		{
			Name: "api_key", Type: "str", Question: true, Order: 1,
			Help: "API authentication key.", Secret: true, Validator: "{{ 'required' if not api_key else '' }}",
		},
		{
			Name: "profile", Type: "str", Question: true, Order: 2,
			ChoicesExpr: "{{ available_profiles }}", When: "{{ runtime_mode == 'docker' }}",
		},
		{Name: "topic", Required: true, Order: -1},
	}
	// GraphQL exposes an absent choice list as []; REST omits it. Both
	// represent no static choices, so normalize that transport difference.
	for i := range inputs {
		if len(inputs[i].Choices) == 0 {
			inputs[i].Choices = nil
		}
	}
	if !reflect.DeepEqual(inputs, want) {
		t.Fatalf("template inputs = %+v, want %+v", inputs, want)
	}
}

func TestRESTMintConnectionToken(t *testing.T) {
	root := t.TempDir()
	writeTestStack(t, root, `version: 1
kind: stack
name: test
`)
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000, JWTSecret: "explicit-secret-1234"})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	t.Cleanup(server.Close)

	body := []byte(`{"actor":"agent-1","scope":["service:read","service:up"],"ttl":"30m"}`)
	resp := doREST[api.ConnectionTokenResponse](t, server, http.MethodPost, "/tokens/mint", body)
	if resp.Actor != "agent-1" || resp.Token == "" {
		t.Fatalf("token response = %+v, want non-empty token for agent-1", resp)
	}
	// The minted token is an operator-API token carrying the requested scope.
	claims, err := server.tokens.Verify(resp.Token, audienceOperator)
	if err != nil {
		t.Fatalf("Verify(operator) error = %v", err)
	}
	if strings.Join(claims.Scope, ",") != "service:read,service:up" {
		t.Fatalf("scope = %#v, want [service:read service:up]", claims.Scope)
	}
}

func TestRESTMintRouteToken(t *testing.T) {
	root := t.TempDir()
	writeTestStack(t, root, `version: 1
kind: stack
name: test
`)
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000, JWTSecret: "explicit-secret-1234"})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	t.Cleanup(server.Close)

	body := []byte(`{"actor":"agent-1","service":"agent-x","ttl":"60s"}`)
	resp := doREST[api.ConnectionTokenResponse](t, server, http.MethodPost, "/tokens/route", body)
	if resp.Actor != "agent-1" || resp.Token == "" {
		t.Fatalf("token response = %+v, want non-empty token for agent-1", resp)
	}
	// The token is bound to that one service's audience and nothing else.
	if _, err := server.tokens.Verify(resp.Token, serviceAudience("agent-x")); err != nil {
		t.Fatalf("Verify(svc:agent-x) error = %v", err)
	}
	if _, err := server.tokens.Verify(resp.Token, audienceOperator); err == nil {
		t.Fatal("route token verified as an operator token; want audience rejection")
	}
}

func TestRESTMintRouteTokenRejectsEmptyService(t *testing.T) {
	root := t.TempDir()
	writeTestStack(t, root, `version: 1
kind: stack
name: test
`)
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	t.Cleanup(server.Close)

	body := []byte(`{"actor":"agent-1","service":""}`)
	req := httptest.NewRequest(http.MethodPost, "/tokens/route", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	server.server.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "service") {
		t.Fatalf("body = %q, want mention of service", rr.Body.String())
	}
}

func TestRESTMintConnectionTokenRejectsEmptyActor(t *testing.T) {
	root := t.TempDir()
	writeTestStack(t, root, `version: 1
kind: stack
name: test
`)
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	t.Cleanup(server.Close)

	body := []byte(`{"actor":""}`)
	req := httptest.NewRequest(http.MethodPost, "/tokens/mint", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	server.server.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "actor") {
		t.Fatalf("body = %q, want mention of actor", rr.Body.String())
	}
}

func TestRESTGitOpsTopologyRejectsInvalidWithCommits(t *testing.T) {
	root := t.TempDir()
	writeTestStack(t, root, `version: 1
kind: stack
name: test
`)
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	t.Cleanup(server.Close)

	req := httptest.NewRequest(http.MethodGet, "/gitops/topology?with_commits=-5", nil)
	rr := httptest.NewRecorder()
	server.server.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

// doREST runs the given request against the server's mux without auth
// (Config.Token is empty by default in these tests). The unauthorized-access
// guard is tested by TestRESTParityEndpointsRequireBearerToken; everything
// else exercises the handler logic.
func doREST[T any](t *testing.T, server *Server, method, path string, body []byte) T {
	t.Helper()
	var reqBody *bytes.Reader
	if body == nil {
		reqBody = bytes.NewReader(nil)
	} else {
		reqBody = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reqBody)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	server.server.Handler.ServeHTTP(rr, req)
	if rr.Code >= 300 {
		t.Fatalf("REST %s %s status = %d, body = %s", method, path, rr.Code, rr.Body.String())
	}
	var out T
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("Unmarshal: %v, body = %s", err, rr.Body.String())
	}
	return out
}

// newRenderedTemplateInputsServer exercises origins written by actual renders,
// including Copier's omission of secret answers.
func newRenderedTemplateInputsServer(t *testing.T) *Server {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "stack")
	templates := make(map[string]string)
	for _, kind := range []string{"stack", "workspace", "service"} {
		template := filepath.Join(base, kind+"-template")
		templates[kind] = template
		if err := os.MkdirAll(filepath.Join(template, "template"), 0o755); err != nil {
			t.Fatal(err)
		}
		config := fmt.Sprintf(`_subdirectory: template
_templates_suffix: .jinja
_answers_file: .copier-answers.yml
_angee:
  kind: %s
  name: example
  inputs:
    slug:
      immutable: true
topic:
  type: str
  default: default-topic
  help: Describe this render.
slug:
  type: str
  default: fixed
token:
  type: str
  secret: true
  default: ""
`, kind)
		if err := os.WriteFile(filepath.Join(template, "copier.yml"), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(templates["stack"], "template", "angee.yaml.jinja"): fmt.Sprintf(`version: 1
kind: stack
name: rendered
template:
  active: %q
  answers_file: .copier-answers.yml
`, templates["stack"]),
		filepath.Join(templates["workspace"], "template", "README.md.jinja"): "{{ topic }}\n",
		filepath.Join(templates["service"], "template", "service.yaml.jinja"): `services:
  {{ service_name }}:
    runtime: container
    image: alpine:3.22
    env:
      TOPIC: "{{ topic }}"
`,
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	platform, err := service.New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := platform.StackInit(t.Context(), templates["stack"], root, map[string]string{"topic": "previous-stack"}, false); err != nil {
		t.Fatalf("StackInit: %v", err)
	}
	if _, err := platform.WorkspaceCreate(t.Context(), api.WorkspaceCreateRequest{
		Template: templates["workspace"], Name: "feature", Inputs: map[string]string{"topic": "previous-workspace"},
	}); err != nil {
		t.Fatalf("WorkspaceCreate: %v", err)
	}
	if _, err := platform.ServiceCreate(t.Context(), api.ServiceCreateRequest{
		Template: templates["service"], Workspace: "feature", Inputs: map[string]string{"topic": "previous-service"},
	}); err != nil {
		t.Fatalf("ServiceCreate: %v", err)
	}
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	return server
}

func TestRESTTemplateInputsRenderedTargets(t *testing.T) {
	server := newRenderedTemplateInputsServer(t)
	for _, tc := range []struct {
		target string
		kind   string
		path   string
	}{
		{"stack", "stack", "/stack/template-inputs"},
		{"workspace/feature", "workspace", "/workspaces/feature/template-inputs"},
		{"service/agent-feature", "service", "/services/agent-feature/template-inputs"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			got := doREST[api.TemplateInputsResponse](t, server, http.MethodGet, tc.path, nil)
			if got.Target != tc.target || got.Template.Kind != tc.kind || got.Recorded["topic"] != "previous-"+tc.kind {
				t.Fatalf("TemplateInputs = %+v", got)
			}
			if !reflect.DeepEqual(got.Unrecorded, []string{"token"}) {
				t.Fatalf("Unrecorded = %v, want [token]", got.Unrecorded)
			}
			if _, exists := got.Recorded["token"]; exists {
				t.Fatalf("secret was recorded: %v", got.Recorded)
			}
			for key := range got.Recorded {
				if strings.HasPrefix(key, "_") {
					t.Fatalf("Copier metadata key %q exposed as an answer", key)
				}
			}
			if len(got.Template.Inputs) != 3 || got.Template.Inputs[1].Name != "slug" || !got.Template.Inputs[1].Immutable || !got.Template.Inputs[2].Secret {
				t.Fatalf("descriptor inputs = %+v", got.Template.Inputs)
			}
		})
	}
}

func TestRESTTemplateInputsMissingOrigin(t *testing.T) {
	root := t.TempDir()
	writeTestStack(t, root, "version: 1\nkind: stack\nname: test\n")
	server, err := NewServer(Config{Root: root, Bind: "127.0.0.1", Port: 9000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/stack/template-inputs", http.StatusBadRequest},
		{"/workspaces/missing/template-inputs", http.StatusNotFound},
		{"/services/missing/template-inputs", http.StatusNotFound},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rr := httptest.NewRecorder()
			server.server.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rr.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tc.status, rr.Body.String())
			}
		})
	}
}
