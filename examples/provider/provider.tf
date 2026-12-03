terraform {
  required_providers {
    aep = {
      source  = "tym83/aep"
      version = "~> 0.5"
    }
  }
}

provider "aep" {
  # Management cluster (Cozystack) running AEP: Organization, ControlPlane,
  # RateCard, ExternalCluster. A kubeconfig with an exec plugin (kubelogin)
  # keeps credentials out of the configuration.
  kubernetes = {
    config_path    = "~/.kube/aep-management"
    config_context = "admin@management"
  }

  # Kubernetes API of the OpenChoreo control plane: projects, components,
  # resources and non-production bindings in the organization namespace.
  openchoreo = {
    config_path = "~/.kube/aep-control-plane"
  }

  # Change and read APIs take the caller's own OIDC token. Here it comes from
  # kubelogin; AEP_OIDC_TOKEN works as well.
  change_api_url = "https://change.aep.example.org"
  read_api_url   = "https://read.aep.example.org"
  oidc = {
    token_command = [
      "kubectl", "oidc-login", "get-token",
      "--oidc-issuer-url=https://id.example.org/realms/aep",
      "--oidc-client-id=openchoreo-cli",
    ]
  }
}
