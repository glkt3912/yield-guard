# --- Service Accounts ---

resource "google_service_account" "backend" {
  account_id   = local.sa_name
  display_name = "yield-guard ${var.env} backend (runtime)"
}

resource "google_service_account" "deployer" {
  account_id   = local.deployer_sa_name
  display_name = "yield-guard ${var.env} deployer (CI/CD)"
}

# Identity for Cloud Scheduler OIDC tokens (/warm). Holds no roles; the backend
# verifies the token's email claim against this SA.
resource "google_service_account" "scheduler" {
  account_id   = local.scheduler_sa_name
  display_name = "yield-guard ${var.env} scheduler (OIDC invoker)"
}

# --- Workload Identity Federation ---

resource "google_iam_workload_identity_pool" "github" {
  workload_identity_pool_id = "github-pool-${var.env}"
  display_name              = "GitHub Actions Pool (${var.env})"
  description               = "OIDC pool for GitHub Actions deployments"
}

resource "google_iam_workload_identity_pool_provider" "github" {
  workload_identity_pool_id          = google_iam_workload_identity_pool.github.workload_identity_pool_id
  workload_identity_pool_provider_id = "github-provider"
  display_name                       = "GitHub OIDC provider"

  oidc {
    issuer_uri = "https://token.actions.githubusercontent.com"
  }

  attribute_mapping = {
    "google.subject"       = "assertion.sub"
    "attribute.actor"      = "assertion.actor"
    "attribute.repository" = "assertion.repository"
  }

  # Only jobs bound to the GitHub Environment can exchange tokens. The environment's
  # deployment branch policy limits it to main, so pushed branches / PRs never get GCP access.
  attribute_condition = "assertion.sub == 'repo:glkt3912/yield-guard:environment:${var.env == "prod" ? "production" : "staging"}'"
}

resource "google_service_account_iam_binding" "wif_impersonation" {
  service_account_id = google_service_account.deployer.name
  role               = "roles/iam.workloadIdentityUser"

  members = [
    "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository/glkt3912/yield-guard"
  ]
}

# --- Deployer SA permissions (CI/CD only) ---
# Least privilege: the deployer only builds/pushes the backend image and deploys Cloud Run
# (deploy-backend.yml). It holds no IAM-admin / storage / secret / billing roles, so a leaked
# GitHub OIDC token cannot escalate privileges (#885). `terraform plan/apply` is run locally
# by a project admin with their own credentials (see docs/security.md).

resource "google_project_iam_member" "deployer_run_developer" {
  project = var.project_id
  role    = "roles/run.developer"
  member  = "serviceAccount:${google_service_account.deployer.email}"
}

resource "google_artifact_registry_repository_iam_member" "deployer_push" {
  # リポジトリは prod TF が作成するが、stg deployer も同リポジトリにプッシュする。
  # google_artifact_registry_repository.backend は prod 専用 (count=0 for stg) なので
  # リソース参照ではなくリポジトリ ID を直接指定する。
  # depends_on でリポジトリ作成後に IAM を付与することを保証する（prod 初回 apply 時の競合防止）。
  # stg では backend が count=0 のため depends_on は空依存となり副作用なし。
  depends_on = [google_artifact_registry_repository.backend]
  repository = "yield-guard"
  location   = var.region
  role       = "roles/artifactregistry.writer"
  member     = "serviceAccount:${google_service_account.deployer.email}"
}

resource "google_service_account_iam_member" "deployer_act_as_backend" {
  # deployer SA impersonates runtime SA when deploying Cloud Run.
  service_account_id = google_service_account.backend.name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.deployer.email}"
}

# --- Runtime SA permissions (Cloud Run only) ---

resource "google_secret_manager_secret_iam_member" "mlit_accessor" {
  secret_id = google_secret_manager_secret.mlit_api_key.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.backend.email}"
}

resource "google_secret_manager_secret_iam_member" "internal_key_accessor" {
  secret_id = google_secret_manager_secret.app_internal_api_key.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.backend.email}"
}

resource "google_secret_manager_secret_iam_member" "gemini_accessor" {
  secret_id = google_secret_manager_secret.gemini_api_key.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.backend.email}"
}

resource "google_project_iam_member" "backend_trace_agent" {
  project = var.project_id
  role    = "roles/cloudtrace.agent"
  member  = "serviceAccount:${google_service_account.backend.email}"
}

resource "google_project_iam_member" "backend_metric_writer" {
  project = var.project_id
  role    = "roles/monitoring.metricWriter"
  member  = "serviceAccount:${google_service_account.backend.email}"
}

resource "google_project_iam_member" "backend_firestore_user" {
  project = var.project_id
  role    = "roles/datastore.user"
  member  = "serviceAccount:${google_service_account.backend.email}"
}

# ─── Billing Stop Cloud Function SA (prod 専用) ────────────────────────────────
resource "google_service_account" "billing_stop" {
  count        = var.env == "prod" ? 1 : 0
  account_id   = "sa-billing-stop-${var.env}"
  display_name = "yield-guard ${var.env} billing stop (Cloud Function)"
}

resource "google_project_iam_member" "billing_stop_run_developer" {
  count   = var.env == "prod" ? 1 : 0
  project = var.project_id
  role    = "roles/run.developer"
  member  = "serviceAccount:${google_service_account.billing_stop[0].email}"
}

resource "google_storage_bucket_iam_member" "billing_stop_storage_viewer" {
  count  = var.env == "prod" ? 1 : 0
  bucket = google_storage_bucket.functions_source[0].name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:${google_service_account.billing_stop[0].email}"
}
