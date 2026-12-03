package provider

// Acceptance tests run against a real AEP installation (the workshop stand)
// when TF_ACC=1. Each test is gated by environment variables and creates only
// disposable fixtures named tfacc-<random>; see acceptance/README.md.

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/tym83/terraform-provider-aep/internal/crdschema"
	"github.com/tym83/terraform-provider-aep/internal/kube"
)

var accProviders = map[string]func() (tfprotov6.ProviderServer, error){
	"aep": providerserver.NewProtocol6WithError(New("acc")()),
}

func requireEnv(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if os.Getenv(n) == "" {
			t.Skipf("%s is not set", n)
		}
	}
}

func envDefault(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func accName() string { return "tfacc-" + acctest.RandStringFromCharSet(8, acctest.CharSetAlphaNum) }

// accKube returns a direct client for CheckDestroy.
func accKube(t *testing.T, cl Cluster) kube.API {
	t.Helper()
	prefix := "AEP_KUBE_"
	if cl == OpenChoreo {
		prefix = "AEP_OPENCHOREO_KUBE_"
	}
	c, err := kube.New(kube.Conn{
		ConfigPath:    os.Getenv(prefix + "CONFIG_PATH"),
		ConfigContext: os.Getenv(prefix + "CONTEXT"),
		Host:          os.Getenv(prefix + "HOST"),
		TokenFile:     os.Getenv(prefix + "TOKEN_FILE"),
	}, 3)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func checkGone(t *testing.T, cl Cluster, group, kind, typeName string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		api := accKube(t, cl)
		k := crdschema.Lookup(group, kind)
		for _, rs := range s.RootModule().Resources {
			if rs.Type != typeName {
				continue
			}
			ns := rs.Primary.Attributes["organization"]
			if ns == "" {
				ns = rs.Primary.Attributes["namespace"]
			}
			o, err := api.Get(context.Background(), gvr(k), ns, rs.Primary.Attributes["name"])
			if err != nil {
				return err
			}
			if o != nil && o.GetDeletionTimestamp() == nil {
				return fmt.Errorf("%s %s/%s still exists", kind, ns, rs.Primary.Attributes["name"])
			}
		}
		return nil
	}
}

func rateCardConfig(name string, vcpu float64, protect bool) string {
	return fmt.Sprintf(`
resource "aep_rate_card" "t" {
  name                = %q
  effective_from      = "2099-01-01T00:00:00Z"
  currency            = "EUR"
  vcpu_hour           = %g
  memory_gib_hour     = 0.003
  external_ip_month   = 3
  bucket_gib_month    = 0.02
  storage_gib_month   = { replicated = 0.08 }
  deletion_protection = %t
}
`, name, vcpu, protect)
}

// TestAccRateCard: create, import, no-diff, immutable replacement, protection
// refusal and destroy of a far-future rate card version.
func TestAccRateCard(t *testing.T) {
	requireEnv(t, "AEP_ACC_RATE_CARD", "AEP_KUBE_CONFIG_PATH")
	name := accName()
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: accProviders,
		CheckDestroy:             checkGone(t, Management, aepGroup, "RateCard", "aep_rate_card"),
		Steps: []resource.TestStep{
			{
				Config: rateCardConfig(name, 0.021, false),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("aep_rate_card.t", "id", name),
					resource.TestCheckResourceAttrSet("aep_rate_card.t", "uid"),
				),
			},
			{
				ResourceName:            "aep_rate_card.t",
				ImportState:             true,
				ImportStateId:           name,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"deletion_protection", "timeout", "status_json", "labels", "annotations"},
			},
			{
				// Rates are immutable: a price change replaces the version.
				Config: rateCardConfig(name, 0.025, false),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("aep_rate_card.t", plancheck.ResourceActionReplace),
				}},
			},
			{Config: rateCardConfig(name, 0.025, true)},
			{
				Config:      rateCardConfig(name, 0.03, true),
				ExpectError: regexp.MustCompile(`deletion\s+protection\s+is\s+enabled`),
			},
			{Config: rateCardConfig(name, 0.025, false)},
		},
	})
}

func declarationsConfig(org, project, env, componentType string, params string) string {
	return fmt.Sprintf(`
resource "aep_project" "t" {
  organization            = %[1]q
  name                    = %[2]q
  deployment_pipeline_ref = { name = "default" }
  type                    = { kind = "ClusterProjectType", name = "default" }
}

resource "aep_component" "t" {
  organization   = %[1]q
  name           = "%[2]s-svc"
  owner          = { project_name = aep_project.t.name }
  component_type = { kind = "ClusterComponentType", name = %[4]q }
  auto_deploy    = false
  parameters     = %[5]s
}

resource "aep_release_binding" "t" {
  organization = %[1]q
  name         = "%[2]s-svc-%[3]s"
  owner        = { project_name = aep_project.t.name, component_name = aep_component.t.name }
  environment  = %[3]q
  component_type_environment_configs = jsonencode({})
}
`, org, project, env, componentType, params)
}

// TestAccOpenChoreoDeclarations: project, component and nonprod binding in an
// existing test organization; import; opaque parameters without diffs;
// refusal of a protected environment.
func TestAccOpenChoreoDeclarations(t *testing.T) {
	requireEnv(t, "AEP_ACC_ORGANIZATION", "AEP_OPENCHOREO_KUBE_CONFIG_PATH")
	org := os.Getenv("AEP_ACC_ORGANIZATION")
	nonprod := envDefault("AEP_ACC_NONPROD_ENV", "dev")
	prod := envDefault("AEP_ACC_PROD_ENV", "prod")
	ct := envDefault("AEP_ACC_COMPONENT_TYPE", "deployment/aep-worker")
	project := accName()
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: accProviders,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(t, OpenChoreo, ocGroup, "ReleaseBinding", "aep_release_binding"),
			checkGone(t, OpenChoreo, ocGroup, "Component", "aep_component"),
			checkGone(t, OpenChoreo, ocGroup, "Project", "aep_project"),
		),
		Steps: []resource.TestStep{
			{
				Config: declarationsConfig(org, project, nonprod, ct, `jsonencode({ replicas = 1 })`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("aep_project.t", "id", org+"/"+project),
					resource.TestCheckResourceAttr("aep_release_binding.t", "environment", nonprod),
				),
			},
			{
				// Equivalent JSON in a different form plans no change.
				Config: declarationsConfig(org, project, nonprod, ct, `"{\"replicas\": 1}"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
			},
			{
				ResourceName:            "aep_component.t",
				ImportState:             true,
				ImportStateId:           org + "/" + project + "-svc",
				ImportStateVerify:       true,
				// auto_deploy = false is not stored by the API server (omitempty), so
				// an import cannot recover it; the next plan still shows no change.
				ImportStateVerifyIgnore: []string{"deletion_protection", "timeout", "labels", "annotations", "parameters", "component_type.kind", "auto_build", "auto_deploy", "workflow", "traits"},
			},
			{
				Config:      declarationsConfig(org, project, prod, ct, `jsonencode({ replicas = 1 })`),
				ExpectError: regexp.MustCompile(`Protected\s+environment`),
			},
		},
	})
}

// TestAccFluxOwnedOrganizationRefused imports an Organization managed by the
// platform repository and expects a refusal.
func TestAccFluxOwnedOrganizationRefused(t *testing.T) {
	requireEnv(t, "AEP_ACC_FLUX_ORGANIZATION", "AEP_KUBE_CONFIG_PATH")
	org := os.Getenv("AEP_ACC_FLUX_ORGANIZATION")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: accProviders,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
resource "aep_organization" "flux" {
  name         = %q
  display_name = "x"
  profile      = "small"
  quotas       = { cpu = "1", memory = "1Gi" }
  environments = [{ name = "dev", tier = "nonprod", change_model = "none" }]
  tiers = { nonprod = {
    cluster  = { version = "v1.35", node_groups = { md0 = { min_replicas = 1, max_replicas = 1, instance_type = "u1.medium" } } }
    services = { allowed_kinds = ["Postgres"] }
  } }
}
`, org),
			ResourceName:  "aep_organization.flux",
			ImportState:   true,
			ImportStateId: org,
			ExpectError:   regexp.MustCompile(`managed\s+by\s+GitOps`),
		}},
	})
}

// TestAccDataSources reads an existing organization through every data source
// whose connection is configured.
func TestAccDataSources(t *testing.T) {
	requireEnv(t, "AEP_ACC_ORGANIZATION", "AEP_KUBE_CONFIG_PATH")
	org := os.Getenv("AEP_ACC_ORGANIZATION")
	cfg := fmt.Sprintf(`
data "aep_organization" "o" { name = %[1]q }
data "aep_environments" "e" { organization = %[1]q }
`, org)
	checks := []resource.TestCheckFunc{
		resource.TestCheckResourceAttr("data.aep_organization.o", "name", org),
		resource.TestCheckResourceAttrSet("data.aep_organization.o", "profile"),
		resource.TestCheckResourceAttrSet("data.aep_environments.e", "environments.0.name"),
	}
	if os.Getenv("AEP_READ_API_URL") != "" && (os.Getenv("AEP_OIDC_TOKEN") != "" || os.Getenv("AEP_OIDC_TOKEN_COMMAND") != "" || os.Getenv("AEP_OIDC_TOKEN_FILE") != "") {
		cfg += fmt.Sprintf(`
data "aep_me" "me" {}
data "aep_services" "s" { organization = %[1]q }
data "aep_compliance" "c" { organization = %[1]q }
`, org)
		checks = append(checks,
			resource.TestCheckResourceAttrSet("data.aep_me.me", "username"),
			resource.TestCheckResourceAttrSet("data.aep_compliance.c", "tiers.0.tier"),
		)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: accProviders,
		Steps:                    []resource.TestStep{{Config: cfg, Check: resource.ComposeAggregateTestCheckFunc(checks...)}},
	})
}

// TestAccChangeRequestReceipt submits one promote request to a protected
// environment and checks that it is reported as pending, not applied. Two
// identical declarations resolve to the same change: this is what makes an
// apply that timed out safe to repeat. The ChangeRequest remains in AEP as an
// audit record (there is no cancel); its justification asks approvers to
// reject it.
func TestAccChangeRequestReceipt(t *testing.T) {
	requireEnv(t, "AEP_ACC_CHANGE_REQUESTS", "AEP_ACC_ORGANIZATION", "AEP_ACC_CHANGE_COMPONENT", "AEP_ACC_CHANGE_PROJECT", "AEP_CHANGE_API_URL")
	org := os.Getenv("AEP_ACC_ORGANIZATION")
	run := accName()
	block := func(name string) string {
		return fmt.Sprintf(`
resource "aep_change_request" %[1]q {
  organization  = %[2]q
  operation     = "promote"
  model         = "normal"
  target        = { kind = "Component", project = %[3]q, name = %[4]q, environment = %[5]q }
  desired       = jsonencode({ releaseName = "%[6]s-does-not-exist" })
  justification = "Terraform provider acceptance test %[6]s: receipt only, please reject"
  wait_for      = "submitted"
}
`, name, org, os.Getenv("AEP_ACC_CHANGE_PROJECT"), os.Getenv("AEP_ACC_CHANGE_COMPONENT"), envDefault("AEP_ACC_PROD_ENV", "prod"), run)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: accProviders,
		Steps: []resource.TestStep{{
			Config: block("a") + block("b"),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("aep_change_request.a", "pending_approval", "true"),
				resource.TestCheckResourceAttrPair("aep_change_request.a", "id", "aep_change_request.b", "id"),
				resource.TestCheckResourceAttrPair("aep_change_request.a", "idempotency_key", "aep_change_request.b", "idempotency_key"),
			),
		}},
	})
}

// TestAccOrganizationLifecycle creates and destroys a whole small
// Organization. It provisions tenants and a cluster, so it is opt-in.
func TestAccOrganizationLifecycle(t *testing.T) {
	requireEnv(t, "AEP_ACC_ORGANIZATION_LIFECYCLE", "AEP_KUBE_CONFIG_PATH")
	name := accName()
	cfg := func(display, profile string, protect bool) string {
		return fmt.Sprintf(`
resource "aep_organization" "t" {
  name                = %q
  display_name        = %q
  profile             = %q
  quotas              = { cpu = "4", memory = "8Gi" }
  environments        = [{ name = "dev", tier = "nonprod", change_model = "none" }]
  tiers = { nonprod = {
    cluster  = { version = %q, node_groups = { md0 = { min_replicas = 1, max_replicas = 1, instance_type = %q } } }
    services = { allowed_kinds = ["Postgres"] }
  } }
  control_plane_ref   = %q
  deletion_protection = %t
  timeout             = "60m"
}
`, name, display, profile, envDefault("AEP_ACC_K8S_VERSION", "v1.35"), envDefault("AEP_ACC_INSTANCE_TYPE", "u1.medium"), envDefault("AEP_ACC_CONTROL_PLANE", "aepcp"), protect)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: accProviders,
		CheckDestroy:             checkGone(t, Management, aepGroup, "Organization", "aep_organization"),
		Steps: []resource.TestStep{
			{Config: cfg("Terraform acceptance", "small", true)},
			{Config: cfg("Terraform acceptance 2", "small", true)},
			{
				Config:      cfg("Terraform acceptance 2", "standard", true),
				ExpectError: regexp.MustCompile(`deletion\s+protection\s+is\s+enabled`),
			},
			{
				ResourceName:            "aep_organization.t",
				ImportState:             true,
				ImportStateId:           name,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"deletion_protection", "timeout", "wait_for_ready", "status_json", "conditions", "ready", "generation", "policy", "labels", "annotations"},
			},
			{Config: cfg("Terraform acceptance 2", "small", false)},
		},
	})
}
