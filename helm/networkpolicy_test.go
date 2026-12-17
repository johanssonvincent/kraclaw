package helm

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"testing"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// Only the fields these tests assert on are modelled: the rendered chart is
// decoded into these structs instead of added API types so the test stays a
// contract on the YAML, not on a client-go version.
type renderedNetworkPolicy struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		PodSelector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"podSelector"`
		PolicyTypes []string `json:"policyTypes"`
		Egress      []struct {
			Ports []struct {
				Port     int32  `json:"port"`
				Protocol string `json:"protocol"`
			} `json:"ports"`
		} `json:"egress"`
	} `json:"spec"`
}

type renderedDeployment struct {
	Spec struct {
		Template struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"template"`
	} `json:"spec"`
}

type renderedChart struct {
	policies    []renderedNetworkPolicy
	deployments []renderedDeployment
}

// renderChart runs `helm template` against this directory (go test executes in
// the chart root) and decodes the documents the tests care about.
func renderChart(t *testing.T, extraArgs ...string) renderedChart {
	t.Helper()

	helmBin, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed; chart rendering tests need the helm CLI")
	}

	args := append([]string{"template", "kraclaw", ".", "--namespace", "kraclaw-test"}, extraArgs...)

	out, err := exec.Command(helmBin, args...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("helm template failed: %v\n%s", err, exitErr.Stderr)
		}

		t.Fatalf("helm template: %v", err)
	}

	var chart renderedChart

	for _, doc := range strings.Split(string(out), "\n---") {
		var probe struct {
			Kind string `json:"kind"`
		}

		if err := decodeDocument(doc, &probe); err != nil {
			t.Fatalf("decode rendered manifest: %v", err)
		}

		switch probe.Kind {
		case "NetworkPolicy":
			var policy renderedNetworkPolicy
			if err := decodeDocument(doc, &policy); err != nil {
				t.Fatalf("decode NetworkPolicy: %v", err)
			}

			chart.policies = append(chart.policies, policy)
		case "Deployment":
			var deploy renderedDeployment
			if err := decodeDocument(doc, &deploy); err != nil {
				t.Fatalf("decode Deployment: %v", err)
			}

			chart.deployments = append(chart.deployments, deploy)
		}
	}

	if len(chart.policies) == 0 {
		t.Fatal("chart rendered no NetworkPolicy")
	}

	return chart
}

// decodeDocument decodes one YAML document from the rendered output. An empty
// document (the leading separator helm emits) is not an error.
func decodeDocument(doc string, target any) error {
	if strings.TrimSpace(doc) == "" {
		return nil
	}

	decoder := utilyaml.NewYAMLToJSONDecoder(strings.NewReader(doc))

	if err := decoder.Decode(target); err != nil && !errors.Is(err, io.EOF) {
		return err
	}

	return nil
}

// allowedEgress returns the set of "port/protocol" pairs an Egress policy
// permits.
func allowedEgress(policy renderedNetworkPolicy) map[string]bool {
	allowed := make(map[string]bool)

	for _, rule := range policy.Spec.Egress {
		for _, port := range rule.Ports {
			protocol := strings.ToUpper(port.Protocol)
			if protocol == "" {
				protocol = "TCP"
			}

			allowed[fmt.Sprintf("%d/%s", port.Port, protocol)] = true
		}
	}

	return allowed
}

// The credproxy NetworkPolicy selects the server pod and is Egress-only, so
// every dependency the server has at runtime must appear in it: an unmatched
// egress is denied by any enforcing CNI. The allowlist used to be DNS + 443
// only, which blocks MySQL and NATS — the server could not open its database or
// its broker, so it never became ready.
func TestCredProxyNetworkPolicyAllowsServerDependencies(t *testing.T) {
	chart := renderChart(t)

	policy := chart.policies[0]

	if len(policy.Spec.PolicyTypes) != 1 || policy.Spec.PolicyTypes[0] != "Egress" {
		t.Fatalf("policy types = %v, want [Egress]", policy.Spec.PolicyTypes)
	}

	allowed := allowedEgress(policy)

	for _, want := range []string{"53/UDP", "53/TCP", "3306/TCP", "4222/TCP", "443/TCP"} {
		if !allowed[want] {
			t.Errorf("egress does not allow %s; allowed = %v (the server pod needs it, and an unmatched egress is denied)", want, allowed)
		}
	}
}

// A policy that selects nothing protects nothing: the podSelector has to match
// the labels the Deployment puts on its pods.
func TestCredProxyNetworkPolicySelectsTheServerPod(t *testing.T) {
	chart := renderChart(t)

	policy := chart.policies[0]
	if len(chart.deployments) == 0 {
		t.Fatal("chart rendered no Deployment")
	}

	podLabels := chart.deployments[0].Spec.Template.Metadata.Labels

	for key, want := range policy.Spec.PodSelector.MatchLabels {
		if got := podLabels[key]; got != want {
			t.Fatalf("policy selector %s=%q does not match the Deployment's pod label %q: the policy selects an empty set", key, want, got)
		}
	}
}

// The ports come from values so a non-default MySQL or NATS port is honoured
// instead of silently blocked.
func TestCredProxyNetworkPolicyFollowsConfiguredPorts(t *testing.T) {
	chart := renderChart(t, "--set", "mysql.port=3307", "--set", "nats.port=4223")

	allowed := allowedEgress(chart.policies[0])

	for _, want := range []string{"3307/TCP", "4223/TCP"} {
		if !allowed[want] {
			t.Errorf("egress does not follow the configured port %s; allowed = %v", want, allowed)
		}
	}
}
