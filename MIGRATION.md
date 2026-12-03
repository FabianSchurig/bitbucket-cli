# Migration from `DrFaust92/terraform-provider-bitbucket`

This guide compares the legacy hand-written provider with the generated `FabianSchurig/bitbucket` provider in this repository.

It intentionally avoids generated field-by-field or HCL diffs. Nested fields, computed attributes, and generated doc structure can otherwise produce misleading migration advice.

It was generated with `python3 scripts/gen_migration.py --output MIGRATION.md`, using:

- current docs from `./docs/`
- legacy docs and source from `https://github.com/DrFaust92/terraform-provider-bitbucket/tree/master`

## What changes first

1. Switch the provider source to `FabianSchurig/bitbucket`.
2. Update provider authentication fields.
3. Rename legacy resources/data sources to the generated equivalents below.
4. Rename common path inputs like `owner` → `workspace` and `repository` → `repo_slug`.
5. Review objects that split into multiple generated resources, especially repositories and variables.

## Importing existing resources

Every resource with a Read operation supports `terraform import`. The import ID is the slash-separated list of the resource's path parameter values, in URL order — the same values you would put in the resource block. Each resource's doc page under `docs/resources/` shows its exact import ID and a ready-to-copy example.

Common formats:

| Resource | Import ID | Example |
|---|---|---|
| `bitbucket_projects` | `workspace/project_key` | `my-workspace/PROJ` |
| `bitbucket_repos` | `workspace/repo_slug` | `my-workspace/my-repo` |
| `bitbucket_pipeline_config` | `workspace/repo_slug` | `my-workspace/my-repo` |
| `bitbucket_branch_restrictions` | `workspace/repo_slug/id` | `my-workspace/my-repo/1` |

Recommended flow: write the resource block with the desired configuration, add an `import` block (Terraform 1.5+) or run `terraform import`, then `terraform plan` to review and reconcile any drift.

```hcl
# 1. Declare the resource with the config you want to enforce
resource "bitbucket_repos" "app" {
  workspace   = "my-workspace"
  repo_slug   = "my-repo"
  description = "Managed by Terraform"
  is_private  = true
}

# 2. Import the existing resource (Terraform 1.5+)
import {
  to = bitbucket_repos.app
  id = "my-workspace/my-repo"
}
```

> Tip: for a large estate, generate one `import` block per repository/project from your existing inventory, run `terraform plan -generate-config-out=…` to scaffold the resource blocks, then trim them down to the fields you want to manage.

## Provider block changes

### Example

```hcl
terraform {
  required_providers {
    bitbucket = {
      source = "FabianSchurig/bitbucket"
    }
  }
}

provider "bitbucket" {
  username = var.bitbucket_username # optional for workspace/repo access tokens
  token    = var.bitbucket_token
}
```

### Provider-level renames and removals

| Legacy | New | Notes |
|---|---|---|
| Provider `password` | Provider `token` | The new provider only accepts `token`; `BITBUCKET_PASSWORD` is replaced by `BITBUCKET_TOKEN`. |
| Provider `oauth_client_id`, `oauth_client_secret`, `oauth_token` | No direct equivalent | The generated provider currently supports API tokens and workspace/repository access tokens only. |
| `owner` | `workspace` | Most repository/project scoped resources renamed the workspace path parameter to match Bitbucket Cloud OpenAPI naming. |
| `repository` or legacy repository name/slug fields | `repo_slug` | The generated provider consistently uses the Bitbucket path parameter name `repo_slug`. |
| Singular resource names like `bitbucket_repository` | Plural/group-based names like `bitbucket_repos` | Generated resources follow API operation groups instead of the legacy hand-written naming scheme. |

## Coverage summary

- Matched legacy resources: **25 / 27**
- Legacy-only resources: **2**
- New-only resources: **30**
- Matched legacy data sources: **12 / 16**
- Legacy-only data sources: **4**
- New-only data sources: **46**

## Quick rename table for matched resources

| Legacy resource | New resource(s) |
|---|---|
| `bitbucket_branch_restriction` | `bitbucket_branch_restrictions` |
| `bitbucket_branching_model` | `bitbucket_branching_model` |
| `bitbucket_commit_file` | `bitbucket_commit_file` |
| `bitbucket_default_reviewers` | `bitbucket_default_reviewers` |
| `bitbucket_deploy_key` | `bitbucket_repo_deploy_keys` |
| `bitbucket_deployment` | `bitbucket_deployments` |
| `bitbucket_deployment_variable` | `bitbucket_deployment_variables` |
| `bitbucket_forked_repository` | `bitbucket_forked_repository` |
| `bitbucket_gpg_key` | `bitbucket_gpg_keys` |
| `bitbucket_hook` | `bitbucket_hooks` |
| `bitbucket_pipeline_schedule` | `bitbucket_pipeline_schedules` |
| `bitbucket_pipeline_ssh_key` | `bitbucket_pipeline_ssh_keys` |
| `bitbucket_pipeline_ssh_known_host` | `bitbucket_pipeline_known_hosts` |
| `bitbucket_project` | `bitbucket_projects` |
| `bitbucket_project_branching_model` | `bitbucket_project_branching_model` |
| `bitbucket_project_default_reviewers` | `bitbucket_project_default_reviewers` |
| `bitbucket_project_group_permission` | `bitbucket_project_group_permissions` |
| `bitbucket_project_user_permission` | `bitbucket_project_user_permissions` |
| `bitbucket_repository` | `bitbucket_repos`, `bitbucket_repo_settings`, `bitbucket_pipeline_config` |
| `bitbucket_repository_group_permission` | `bitbucket_repo_group_permissions` |
| `bitbucket_repository_user_permission` | `bitbucket_repo_user_permissions` |
| `bitbucket_repository_variable` | `bitbucket_pipeline_variables` |
| `bitbucket_ssh_key` | `bitbucket_ssh_keys` |
| `bitbucket_workspace_hook` | `bitbucket_workspace_hooks` |
| `bitbucket_workspace_variable` | `bitbucket_workspace_pipeline_variables` |

## Quick rename table for matched data sources

| Legacy data source | New data source(s) |
|---|---|
| `bitbucket_current_user` | `bitbucket_current_user` |
| `bitbucket_deployment` | `bitbucket_deployments` |
| `bitbucket_deployments` | `bitbucket_deployments` |
| `bitbucket_file` | `bitbucket_commit_file` |
| `bitbucket_hook_types` | `bitbucket_hook_types` |
| `bitbucket_pipeline_oidc_config` | `bitbucket_pipeline_oidc` |
| `bitbucket_pipeline_oidc_config_keys` | `bitbucket_pipeline_oidc_keys` |
| `bitbucket_project` | `bitbucket_projects` |
| `bitbucket_repository` | `bitbucket_repos` |
| `bitbucket_user` | `bitbucket_users` |
| `bitbucket_workspace` | `bitbucket_workspaces` |
| `bitbucket_workspace_members` | `bitbucket_workspace_members` |

## Matched legacy resources

### `bitbucket_branch_restriction`

- New equivalent(s): `bitbucket_branch_restrictions`
- Legacy docs: [`bitbucket_branch_restriction`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/branch_restriction.md)
- New docs: [`bitbucket_branch_restrictions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/branch-restrictions.md)

### `bitbucket_branching_model`

- New equivalent(s): `bitbucket_branching_model`
- Legacy docs: [`bitbucket_branching_model`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/branching_model.md)
- New docs: [`bitbucket_branching_model`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/branching-model.md)

### `bitbucket_commit_file`

- New equivalent(s): `bitbucket_commit_file`
- Legacy docs: [`bitbucket_commit_file`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/commit_file.md)
- New docs: [`bitbucket_commit_file`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/commit-file.md)

### `bitbucket_default_reviewers`

- New equivalent(s): `bitbucket_default_reviewers`
- Legacy docs: [`bitbucket_default_reviewers`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/default_reviewers.md)
- New docs: [`bitbucket_default_reviewers`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/default-reviewers.md)

### `bitbucket_deploy_key`

- New equivalent(s): `bitbucket_repo_deploy_keys`
- Legacy docs: [`bitbucket_deploy_key`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/deploy_key.md)
- New docs: [`bitbucket_repo_deploy_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/repo-deploy-keys.md)
- Notes: The generated provider exposes deploy keys as `bitbucket_repo_deploy_keys` and also has separate project-level deploy key resources.

### `bitbucket_deployment`

- New equivalent(s): `bitbucket_deployments`
- Legacy docs: [`bitbucket_deployment`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/deployment.md)
- New docs: [`bitbucket_deployments`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/deployments.md)
- Notes: Each `bitbucket_deployments` instance manages one environment: `name`, `environment_type = { name = ... }` (legacy `stage`) and `restrictions = { admin_only = ... }`. Renames apply in place; changing the type replaces the environment. See the [deployment environments guide](./docs/guides/deployment-environments.md) for importing existing environments.

### `bitbucket_deployment_variable`

- New equivalent(s): `bitbucket_deployment_variables`
- Legacy docs: [`bitbucket_deployment_variable`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/deployment_variable.md)
- New docs: [`bitbucket_deployment_variables`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/deployment-variables.md)

### `bitbucket_forked_repository`

- New equivalent(s): `bitbucket_forked_repository`
- Legacy docs: [`bitbucket_forked_repository`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/forked_repository.md)
- New docs: [`bitbucket_forked_repository`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/forked-repository.md)

### `bitbucket_gpg_key`

- New equivalent(s): `bitbucket_gpg_keys`
- Legacy docs: [`bitbucket_gpg_key`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/gpg_key.md)
- New docs: [`bitbucket_gpg_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/gpg-keys.md)

### `bitbucket_hook`

- New equivalent(s): `bitbucket_hooks`
- Legacy docs: [`bitbucket_hook`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/hook.md)
- New docs: [`bitbucket_hooks`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/hooks.md)

### `bitbucket_pipeline_schedule`

- New equivalent(s): `bitbucket_pipeline_schedules`
- Legacy docs: [`bitbucket_pipeline_schedule`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/pipeline_schedule.md)
- New docs: [`bitbucket_pipeline_schedules`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pipeline-schedules.md)

### `bitbucket_pipeline_ssh_key`

- New equivalent(s): `bitbucket_pipeline_ssh_keys`
- Legacy docs: [`bitbucket_pipeline_ssh_key`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/pipeline_ssh_key.md)
- New docs: [`bitbucket_pipeline_ssh_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pipeline-ssh-keys.md)

### `bitbucket_pipeline_ssh_known_host`

- New equivalent(s): `bitbucket_pipeline_known_hosts`
- Legacy docs: [`bitbucket_pipeline_ssh_known_host`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/pipeline_ssh_known_host.md)
- New docs: [`bitbucket_pipeline_known_hosts`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pipeline-known-hosts.md)

### `bitbucket_project`

- New equivalent(s): `bitbucket_projects`
- Legacy docs: [`bitbucket_project`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/project.md)
- New docs: [`bitbucket_projects`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/projects.md)

### `bitbucket_project_branching_model`

- New equivalent(s): `bitbucket_project_branching_model`
- Legacy docs: [`bitbucket_project_branching_model`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/project_branching_model.md)
- New docs: [`bitbucket_project_branching_model`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/project-branching-model.md)

### `bitbucket_project_default_reviewers`

- New equivalent(s): `bitbucket_project_default_reviewers`
- Legacy docs: [`bitbucket_project_default_reviewers`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/project_default_reviewers.md)
- New docs: [`bitbucket_project_default_reviewers`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/project-default-reviewers.md)

### `bitbucket_project_group_permission`

- New equivalent(s): `bitbucket_project_group_permissions`
- Legacy docs: [`bitbucket_project_group_permission`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/project_group_permission.md)
- New docs: [`bitbucket_project_group_permissions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/project-group-permissions.md)

### `bitbucket_project_user_permission`

- New equivalent(s): `bitbucket_project_user_permissions`
- Legacy docs: [`bitbucket_project_user_permission`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/project_user_permission.md)
- New docs: [`bitbucket_project_user_permissions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/project-user-permissions.md)

### `bitbucket_repository`

- New equivalent(s): `bitbucket_repos`, `bitbucket_repo_settings`, `bitbucket_pipeline_config`
- Legacy docs: [`bitbucket_repository`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/repository.md)
- New docs: [`bitbucket_repos`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/repos.md), [`bitbucket_repo_settings`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/repo-settings.md), [`bitbucket_pipeline_config`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pipeline-config.md)
- Notes: The legacy repository resource bundled core repository CRUD, pipeline enablement, and override-settings flags. In the new provider, core CRUD stays on `bitbucket_repos`, pipeline enablement moves to `bitbucket_pipeline_config`, and repository settings have their own `bitbucket_repo_settings` resource.

### `bitbucket_repository_group_permission`

- New equivalent(s): `bitbucket_repo_group_permissions`
- Legacy docs: [`bitbucket_repository_group_permission`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/repository_group_permission.md)
- New docs: [`bitbucket_repo_group_permissions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/repo-group-permissions.md)

### `bitbucket_repository_user_permission`

- New equivalent(s): `bitbucket_repo_user_permissions`
- Legacy docs: [`bitbucket_repository_user_permission`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/repository_user_permission.md)
- New docs: [`bitbucket_repo_user_permissions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/repo-user-permissions.md)

### `bitbucket_repository_variable`

- New equivalent(s): `bitbucket_pipeline_variables`
- Legacy docs: [`bitbucket_repository_variable`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/repository_variable.md)
- New docs: [`bitbucket_pipeline_variables`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pipeline-variables.md)
- Notes: Legacy repository variables map to the pipelines variable API. Use `bitbucket_pipeline_variables` and rename `owner`/`repository` to `workspace`/`repo_slug`.

### `bitbucket_ssh_key`

- New equivalent(s): `bitbucket_ssh_keys`
- Legacy docs: [`bitbucket_ssh_key`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/ssh_key.md)
- New docs: [`bitbucket_ssh_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/ssh-keys.md)

### `bitbucket_workspace_hook`

- New equivalent(s): `bitbucket_workspace_hooks`
- Legacy docs: [`bitbucket_workspace_hook`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/workspace_hook.md)
- New docs: [`bitbucket_workspace_hooks`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/workspace-hooks.md)

### `bitbucket_workspace_variable`

- New equivalent(s): `bitbucket_workspace_pipeline_variables`
- Legacy docs: [`bitbucket_workspace_variable`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/workspace_variable.md)
- New docs: [`bitbucket_workspace_pipeline_variables`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/workspace-pipeline-variables.md)
- Notes: Workspace variables now live under the pipelines API as `bitbucket_workspace_pipeline_variables`.

## Legacy-only resources

### `bitbucket_group`

- New equivalent(s): none
- Legacy docs: [`bitbucket_group`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/group.md)
- Notes: Workspace group management is not currently exposed by the generated provider because those endpoints are not represented in the generated Terraform docs.

### `bitbucket_group_membership`

- New equivalent(s): none
- Legacy docs: [`bitbucket_group_membership`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/resources/group_membership.md)
- Notes: Group membership management is not currently exposed by the generated provider.

## Matched legacy data sources

### `bitbucket_current_user`

- New equivalent(s): `bitbucket_current_user`
- Legacy docs: [`bitbucket_current_user`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/current_user.md)
- New docs: [`bitbucket_current_user`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/current-user.md)
- Notes: The legacy data source also fetched `/user/emails`. The generated provider splits that into `bitbucket_current_user` plus `bitbucket_user_emails` when you need email addresses.

### `bitbucket_deployment`

- New equivalent(s): `bitbucket_deployments`
- Legacy docs: [`bitbucket_deployment`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/deployment.md)
- New docs: [`bitbucket_deployments`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/deployments.md)
- Notes: Use `bitbucket_deployments` with the identifying path parameters for a single deployment; omit the single-resource expectation and treat the response as the generic deployment payload.

### `bitbucket_deployments`

- New equivalent(s): `bitbucket_deployments`
- Legacy docs: [`bitbucket_deployments`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/deployments.md)
- New docs: [`bitbucket_deployments`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/deployments.md)

### `bitbucket_file`

- New equivalent(s): `bitbucket_commit_file`
- Legacy docs: [`bitbucket_file`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/file.md)
- New docs: [`bitbucket_commit_file`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/commit-file.md)
- Notes: The legacy `bitbucket_file` data source maps most closely to `bitbucket_commit_file`, which reads file content via the commit-file endpoint.

### `bitbucket_hook_types`

- New equivalent(s): `bitbucket_hook_types`
- Legacy docs: [`bitbucket_hook_types`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/hook_types.md)
- New docs: [`bitbucket_hook_types`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/hook-types.md)

### `bitbucket_pipeline_oidc_config`

- New equivalent(s): `bitbucket_pipeline_oidc`
- Legacy docs: [`bitbucket_pipeline_oidc_config`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/pipeline_oidc_config.md)
- New docs: [`bitbucket_pipeline_oidc`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pipeline-oidc.md)

### `bitbucket_pipeline_oidc_config_keys`

- New equivalent(s): `bitbucket_pipeline_oidc_keys`
- Legacy docs: [`bitbucket_pipeline_oidc_config_keys`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/pipeline_oidc_config_keys.md)
- New docs: [`bitbucket_pipeline_oidc_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pipeline-oidc-keys.md)

### `bitbucket_project`

- New equivalent(s): `bitbucket_projects`
- Legacy docs: [`bitbucket_project`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/project.md)
- New docs: [`bitbucket_projects`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/projects.md)

### `bitbucket_repository`

- New equivalent(s): `bitbucket_repos`
- Legacy docs: [`bitbucket_repository`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/repository.md)
- New docs: [`bitbucket_repos`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/repos.md)

### `bitbucket_user`

- New equivalent(s): `bitbucket_users`
- Legacy docs: [`bitbucket_user`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/user.md)
- New docs: [`bitbucket_users`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/users.md)

### `bitbucket_workspace`

- New equivalent(s): `bitbucket_workspaces`
- Legacy docs: [`bitbucket_workspace`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/workspace.md)
- New docs: [`bitbucket_workspaces`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/workspaces.md)

### `bitbucket_workspace_members`

- New equivalent(s): `bitbucket_workspace_members`
- Legacy docs: [`bitbucket_workspace_members`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/workspace_members.md)
- New docs: [`bitbucket_workspace_members`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/workspace-members.md)

## Legacy-only data sources

### `bitbucket_group`

- New equivalent(s): none
- Legacy docs: [`bitbucket_group`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/group.md)
- Notes: Group lookup is not currently exposed by the generated provider.

### `bitbucket_group_members`

- New equivalent(s): none
- Legacy docs: [`bitbucket_group_members`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/group_members.md)
- Notes: Group member lookup is not currently exposed by the generated provider.

### `bitbucket_groups`

- New equivalent(s): none
- Legacy docs: [`bitbucket_groups`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/groups.md)
- Notes: Group listing is not currently exposed by the generated provider.

### `bitbucket_ip_ranges`

- New equivalent(s): none
- Legacy docs: [`bitbucket_ip_ranges`](https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/data-sources/ip_ranges.md)
- Notes: The generated provider does not currently expose Bitbucket IP ranges as a Terraform data source.

## New provider-only resources

- [`bitbucket_addon`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/addon.md)
- [`bitbucket_annotations`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/annotations.md)
- [`bitbucket_commit_statuses`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/commit-statuses.md)
- [`bitbucket_commits`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/commits.md)
- [`bitbucket_current_user`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/current-user.md)
- [`bitbucket_downloads`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/downloads.md)
- [`bitbucket_hook_types`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/hook-types.md)
- [`bitbucket_pipeline_caches`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pipeline-caches.md)
- [`bitbucket_pipeline_oidc`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pipeline-oidc.md)
- [`bitbucket_pipeline_oidc_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pipeline-oidc-keys.md)
- [`bitbucket_pipelines`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pipelines.md)
- [`bitbucket_pr`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pr.md)
- [`bitbucket_pr_comments`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/pr-comments.md)
- [`bitbucket_project_branch_restrictions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/project-branch-restrictions.md)
- [`bitbucket_project_branch_restrictions_by_branch_type`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/project-branch-restrictions-by-branch-type.md)
- [`bitbucket_project_branch_restrictions_by_pattern`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/project-branch-restrictions-by-pattern.md)
- [`bitbucket_project_deploy_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/project-deploy-keys.md)
- [`bitbucket_properties`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/properties.md)
- [`bitbucket_refs`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/refs.md)
- [`bitbucket_repo_runners`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/repo-runners.md)
- [`bitbucket_reports`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/reports.md)
- [`bitbucket_search`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/search.md)
- [`bitbucket_snippets`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/snippets.md)
- [`bitbucket_tags`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/tags.md)
- [`bitbucket_user_emails`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/user-emails.md)
- [`bitbucket_users`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/users.md)
- [`bitbucket_workspace_members`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/workspace-members.md)
- [`bitbucket_workspace_permissions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/workspace-permissions.md)
- [`bitbucket_workspace_runners`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/workspace-runners.md)
- [`bitbucket_workspaces`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/resources/workspaces.md)

## New provider-only data sources

- [`bitbucket_addon`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/addon.md)
- [`bitbucket_annotations`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/annotations.md)
- [`bitbucket_branch_restrictions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/branch-restrictions.md)
- [`bitbucket_branching_model`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/branching-model.md)
- [`bitbucket_commit_statuses`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/commit-statuses.md)
- [`bitbucket_commits`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/commits.md)
- [`bitbucket_default_reviewers`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/default-reviewers.md)
- [`bitbucket_deployment_variables`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/deployment-variables.md)
- [`bitbucket_downloads`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/downloads.md)
- [`bitbucket_forked_repository`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/forked-repository.md)
- [`bitbucket_gpg_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/gpg-keys.md)
- [`bitbucket_hooks`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/hooks.md)
- [`bitbucket_pipeline_caches`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pipeline-caches.md)
- [`bitbucket_pipeline_config`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pipeline-config.md)
- [`bitbucket_pipeline_known_hosts`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pipeline-known-hosts.md)
- [`bitbucket_pipeline_schedules`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pipeline-schedules.md)
- [`bitbucket_pipeline_ssh_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pipeline-ssh-keys.md)
- [`bitbucket_pipeline_variables`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pipeline-variables.md)
- [`bitbucket_pipelines`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pipelines.md)
- [`bitbucket_pr`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pr.md)
- [`bitbucket_pr_comments`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/pr-comments.md)
- [`bitbucket_project_branch_restrictions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/project-branch-restrictions.md)
- [`bitbucket_project_branch_restrictions_by_branch_type`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/project-branch-restrictions-by-branch-type.md)
- [`bitbucket_project_branch_restrictions_by_pattern`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/project-branch-restrictions-by-pattern.md)
- [`bitbucket_project_branching_model`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/project-branching-model.md)
- [`bitbucket_project_default_reviewers`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/project-default-reviewers.md)
- [`bitbucket_project_deploy_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/project-deploy-keys.md)
- [`bitbucket_project_group_permissions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/project-group-permissions.md)
- [`bitbucket_project_user_permissions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/project-user-permissions.md)
- [`bitbucket_properties`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/properties.md)
- [`bitbucket_refs`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/refs.md)
- [`bitbucket_repo_deploy_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/repo-deploy-keys.md)
- [`bitbucket_repo_group_permissions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/repo-group-permissions.md)
- [`bitbucket_repo_runners`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/repo-runners.md)
- [`bitbucket_repo_settings`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/repo-settings.md)
- [`bitbucket_repo_user_permissions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/repo-user-permissions.md)
- [`bitbucket_reports`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/reports.md)
- [`bitbucket_search`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/search.md)
- [`bitbucket_snippets`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/snippets.md)
- [`bitbucket_ssh_keys`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/ssh-keys.md)
- [`bitbucket_tags`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/tags.md)
- [`bitbucket_user_emails`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/user-emails.md)
- [`bitbucket_workspace_hooks`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/workspace-hooks.md)
- [`bitbucket_workspace_permissions`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/workspace-permissions.md)
- [`bitbucket_workspace_pipeline_variables`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/workspace-pipeline-variables.md)
- [`bitbucket_workspace_runners`](https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs/data-sources/workspace-runners.md)

## Can this be automated?

Only partly. The rename tables are useful, but the actual migration still needs a human review against the authoritative docs.

Good candidates for an automated rewrite later:

- provider source replacement
- provider auth field rename (`password` → `token`)
- direct resource/data source renames where there is a 1:1 mapping

Cases that still need manual review:

- legacy objects that split into multiple generated resources
- objects missing from one provider or the other
- nested or computed fields
- fields whose semantics changed even when the name looks similar

## `bb-mcp`: `mcp_config.yaml` is merged over the defaults

Earlier `bb-mcp` releases used a user `mcp_config.yaml` *instead of* the embedded default configuration. It is now merged over the defaults, so a file with a single `tool_overrides` entry keeps the default `DELETE` denial and the hidden `bitbucket_addon` / `bitbucket_properties` tools.

If you relied on the old replace semantics:

- To expose `DELETE`, set `server.allowed_methods` explicitly, e.g. `["GET", "POST", "PUT", "PATCH", "DELETE"]`.
- To show every tool, set `server.ignored_tools: []`.
- Default description overrides stay unless you override them; set `description: ""` to fall back to the generated description.
- `allowed_methods: []` used to allow every method and is now a startup error. List the methods you want explicitly.

See [Configuration merge semantics](./docs/mcp.md#configuration-merge-semantics).

## `bb-mcp`: operation description overrides reach clients

`tool_overrides.<tool>.operations.<id>.description` used to appear only in [tools-reference.md](docs/tools-reference.md). It now also replaces the operation's summary in the `operation` parameter description that clients receive in `tools/list`. With the default configuration this adds the curated guidance for 23 operations across 7 tools (about 4 KB). To keep the old text for an operation, set its override to `""` in your `mcp_config.yaml`.

## `bb-mcp`: list results are bounded

Earlier `bb-mcp` releases followed every page of a list, so listing pull requests or repositories could return hundreds of items. List operations now return at most `limit` items (default 30, max 100) and end with a `# showing 30 of 76 — pass cursor=…` line when more items exist.

- To get more items, pass the `cursor` from that line with the same operation and parameters, or raise `limit`.
- Prefer narrowing with Bitbucket's `q` filter over paging through long lists.
- `bb-cli` still returns every page by default (`--all=true`) and gains `--limit`. The Terraform provider always reads complete lists.

See [List results are bounded](./docs/mcp.md#list-results-are-bounded).

## `bb-mcp`: concise results by default

Tool results used to contain the whole Bitbucket response. They now default to `view: "concise"`: pull requests show their key fields (getting one drops from about 6,200 to about 720 tokens on the test fixture), and other responses leave out links other than the web page, avatars, server-rendered HTML, summaries that repeat the description, and empty values. Long text is cut and a `# truncated: …` footer says how to get it.

- To get the previous output for a call, pass `view: "full"`. To choose fields, pass `fields`, e.g. `["id","title","author.display_name"]`; an unknown field returns an error listing the valid keys.
- With `--output json`, shaped results are compact JSON; `view: "full"` keeps the previous indented JSON.
- Markdown tables are no longer padded to a common column width, and multi-line values in tables are put on one line, in `bb-mcp` and in `bb-cli --output markdown`. `bb-cli` otherwise still shows the full response, and `--output json` is unchanged.
- `tools/list` grows by about 1,600 tokens (the two arguments on every tool).

See [Concise results](./docs/mcp.md#concise-results).

## `bb-mcp`: switching to tiered tools

`grouped` stays the default mode and its tools are unchanged, apart from the corrected `bitbucket_deployments` operation guidance (it named the non-existent operations `findDeployments` and `findEnvironments`; it now describes `getDeploymentsForRepository` and `getEnvironmentsForRepository`).

To switch, set `server.mode: tiered` in `mcp_config.yaml` or start `bb-mcp --mode tiered`. Then:

- Each `bitbucket_<group>` tool becomes up to three tools, `bitbucket_<group>_read`, `_write` and `_destructive`, annotated with `readOnlyHint` / `destructiveHint`. Merge and decline move to `bitbucket_pr_destructive`.
- Pass the request body as one `body` object, e.g. `{"title": "T", "source": {"branch": {"name": "feature"}}}`, instead of `body_title` and `body_source_branch_name`. Tiered tools do not advertise `body_*` fields.
- `tool_overrides` and `ignored_tools` keyed by `bitbucket_<group>` keep working and apply to every tier of the group. Clients or prompts that call tools by name must use the tier names; the built-in Playbooks resolve them automatically.

New settings that work in both modes: `read_only` / `--read-only`, `toolsets` / `--toolsets` and `exclude_tools` / `--exclude-tools`. The default `allowed_methods` blocks `DELETE` but not merge or decline, which are `POST`s; use `--read-only` or `exclude_tools: [bitbucket_pr_destructive]` to block them. See [Tool modes](./docs/mcp.md#tool-modes).

## `bb-mcp`: CSV results and more view presets

Tool results are now encoded as CSV by default (`--output csv`): a list is a header row of dot paths and one row per item, a single object `field: value` lines. On the test fixtures this is the smallest encoding, e.g. a diffstat of 51 files costs about 1,060 tokens instead of 1,250 as a markdown table (7,900 for the full response).

- To keep the previous encoding, start the server with `--output markdown`.
- A truncated list ends with `# total: 76` and `# next: <cursor>` lines instead of `# showing 30 of 76 — pass cursor=…`; pass the `next` value as `cursor`. The other formats keep the old footer.
- PR comments, commits, diffstat, pipelines, pipeline steps, repositories and workspaces have `concise`/`detailed` presets now, like pull requests. Comment text is never cut. Pass `view: "full"` for the whole response.
- `--output id` uses each resource's identifier, e.g. the file path for diffstat entries, which previously returned an error.
- Patches, diffs and logs longer than 32,000 bytes are cut at a line end in the `concise` view, with a `# truncated: showing lines 1-N of M …` note; pass `view: "full"` for the whole text.

See [Encodings](./docs/mcp.md#encodings) and [View presets](./docs/mcp.md#view-presets).

## `bb-mcp`: catalog mode

A third tool mode, `catalog` (`server.mode: catalog` or `bb-mcp --mode catalog`), lists about 1,550 tokens of tools instead of about 37,200 (`grouped`) or 15,000 (`tiered`), and still reaches every operation. `grouped` stays the default.

- `bitbucket_discover(query, group?)` returns the 5 best operation ids for a plain-language query, with their inputs; `bitbucket_describe(operation)` shows the full parameters and body schema.
- `bitbucket_execute_read`, `_write` and `_destructive` run an operation by id: parameters and `body` go into `inputs`, `limit`, `cursor`, `view` and `fields` next to it. A call with the wrong tier names the right tool; an unknown id returns the 3 closest ids.
- `server.primary_tools` (default `listPullRequests`, `getAPullRequest`, `listCommentsOnAPullRequest`, `getPipelinesForRepository`) adds a dedicated `bitbucket_<operation id>` tool per listed operation.
- All policy settings apply. `--read-only` removes `bitbucket_execute_write` and `bitbucket_execute_destructive`, and `exclude_tools: [bitbucket_execute_destructive]` hides destructive operations in every mode.

Clients or prompts that call tools by name must use the catalog names; the built-in Playbooks resolve them automatically. See [Catalog mode](./docs/mcp.md#catalog-mode).

## `bb-mcp`: `bitbucket_comments_griller` is now the `triage_pr_comments` workflow

The `bitbucket_comments_griller` Playbook prompt is replaced by the `triage_pr_comments` prompt. It calls the new `triage_pr_comments` tool, which fetches the open tasks and unresolved human comments of the pull request in one call, instead of telling the model to list and filter comments itself. The grilling guidance is unchanged.

- Clients that request the prompt by name need to use `triage_pr_comments`.
- The tool infers the pull request from the checked-out branch, so the prompt's `pull_request_id` argument is now optional.
- Hide the tool and its prompt with `exclude_tools: [triage_pr_comments]`.

See [Workflow tools](./docs/mcp.md#workflow-tools) and [Workflows](./docs/workflows.md).

## `bb-mcp` and workflows: `bitbucket_pr_reviewer` is now `pr_review_context` and `get_pr_diff_chunk`

Two new workflows (exposed as MCP tools, MCP prompt and `bb-cli wf` commands) let a review agent read a pull request in bounded pieces instead of fetching its whole patch (210,000 tokens for one real pull request):

- `pr_review_context` (MCP tool, MCP prompt replacing the `bitbucket_pr_reviewer` Playbook, and `bb-cli wf pr-review-context`) returns the summary, the changed files as a CSV table (path, status, lines added and removed), build statuses and the open blockers within 4,000 tokens; on the 51-file test fixture it costs about 1,640. Lockfiles and generated files are not listed but counted and named in one `# note: excluded …` line.
- `get_pr_diff_chunk` (MCP tool with `file`, `hunk`, `cursor`, and `bb-cli wf get-pr-diff-chunk [--file <path>] [--hunk <n>]`) returns the diff one file and hunk at a time; long hunks come in parts with their own `@@` line numbers. Without `file` it walks every listed file and skips files with a `Code generated … DO NOT EDIT` or `@generated` header. Its cursor fails once the pull request gets new commits; start again without it.
- Clients that requested the `bitbucket_pr_reviewer` prompt need to use `pr_review_context`. Because the workflow infers the pull request from the checked-out branch, `pull_request_id` is now optional. Hide either tool with `exclude_tools` (hiding `get_pr_diff_chunk` also hides the `pr_review_context` prompt).
- Truncated pull request diffs and patches (`getThePatchForAPullRequest`, `listChangesInAPullRequest`) now point at `get_pr_diff_chunk` instead of `view=full`.
- The exclusion globs are the workflows' `vars.exclude`; to change them, copy both workflows into your user workflow file.

User workflow files can use the new building blocks: `inputs` (typed MCP tool properties and CLI flags), `${input.<name>}`, `${steps.<id>.<path>}`, `output.sections` (with `table` and `verbatim`), `{{tool "<workflow>"}}` in prompts, and the step kinds `diff_filter` and `diff_split`. See [Workflow tools](./docs/mcp.md#workflow-tools) and [Workflows](./docs/workflows.md).

## `bb-cli` and `bb-mcp`: `diagnose_pipeline_failure` workflow

A new workflow explains a failed pipeline without downloading its logs. The `diagnose_pipeline_failure` MCP tool (optional `pipeline`, `cursor`) and `bb-cli wf diagnose-pipeline-failure [--pipeline <uuid>]` take the latest `FAILED` or `ERROR` pipeline of the checked-out branch (or the pipeline given) and return its failed steps, the failed tests of published test reports, and otherwise the error lines of each step log with three lines of context. It reads only the last 256 KB of a log with an HTTP `Range` request (1 MB when nothing matched); on the test fixture a 3 MB log costs about 400 tokens.

- The tool is read-only and listed only when the configuration exposes the pipeline operations it calls (`read_only`, `toolsets`, `exclude_tools`, `allowed_methods`); hide it with `exclude_tools: [diagnose_pipeline_failure]`.
- The error patterns (gcc/clang, Go, pytest, Maven, npm and a generic `exit code N`) are YAML: set `toolchains` on the `log_extract` step in your user workflow file to change them.
- User workflow files can use the new step kinds `pipeline_select`, `pipeline_steps`, `test_reports` and `log_extract`, and `output.max_text`.

See [Workflow tools](./docs/mcp.md#workflow-tools) and [Workflows](./docs/workflows.md).

## `bb-mcp` & `bb-cli`: write workflows with stateless confirmation (`prepare_pr_context`, `open_pr`)

Workflows now support write and destructive steps with stateless confirmation, plus a `git` step kind and two new built-in workflows: `prepare_pr_context` (`read`) and `open_pr` (`write`).

- Calling a write workflow without a confirmation token performs no git push and no API write: it returns the resolved plan and an HMAC confirmation token (`BB_MCP_WORKFLOW_KEY`, falling back to a random per-process key; 10-minute expiry). Retries run writes only if the freshly resolved plan hashes to the same value.
- `bb-mcp` maps confirmation-required results to MCP `input_required` (`InputRequests` + `RequestState`) for clients supporting form elicitation, or returns `# confirm: <token>` for `confirm` retries. `bb-cli wf open-pr` prints the plan and prompts `Proceed? [y/N]: ` (`--yes` skips the prompt).
- User-defined write workflows are allowed by default whenever policy exposes their operations; destructive workflows require `server.allow_destructive_workflows: true` in `mcp_config.yaml`.
- `createAPullRequest` and `updateAPullRequest` now expose `source.branch.name` and `destination.branch.name` in the catalog, CLI flags (`--source-branch-name`, `--destination-branch-name`) and Terraform provider.

See [Write workflows and stateless confirmation](./docs/workflows.md#write-workflows-and-stateless-confirmation).

## `bb-mcp` and workflows: `apply_pr_feedback` maps review comments onto local lines

A new workflow, `apply_pr_feedback` (exposed as an MCP tool, an MCP prompt extending the Comments Griller flow, and `bb-cli wf apply-pr-feedback`), maps unresolved human review comments from the commit they were written on onto the current local git working tree:

- Uses the new `map_anchors` step kind (`git diff -M -U0 <commit> HEAD` composed with uncommitted working-tree edits) to walk hunks, follow renames, and classify each inline comment as `exact`, `shifted` (with `shift` delta), `fuzzy` (with `original_line` and `reason`), or `lost` (deleted line/file, binary change, or missing commit).
- Groups output by local file (`output.group_by: path`, general comments under `(general)`) with replies kept immediately after their thread root, comment bodies framed as quoted data (`>`), thread links, and a stateless `# note: handle: <workspace>/<repo>#<id>@<commit>` for follow-up thread resolution.
- Infers workspace, repository and pull request from the current git checkout with zero arguments, and stays within 3,000 tokens per page (about 854 tokens on the benchmark pull request fixture). Hide the tool and prompt with `exclude_tools: [apply_pr_feedback]`.

See [Workflow tools](./docs/mcp.md#workflow-tools) and [Workflows](./docs/workflows.md).

## `bb-cli`: everyday commands (`pr checkout`, `pr create --fill`, `pipeline logs --failed`) and short aliases

`bb-cli` now adds `gh`-style everyday commands and short command aliases backed by the same workflows and `operation.Build` request pipeline as `bb-mcp`:

- `bb-cli pr checkout <id> [--worktree] [--worktree-dir <dir>]` fetches the PR source branch via `getAPullRequest` and checks it out locally via the `git` step kind (`workflow.GitCheckout`), refusing when the working tree has uncommitted changes unless `--worktree` is passed.
- `bb-cli pr create --fill [--yes]` runs `prepare_pr_context` then `open_pr`, pre-filling the title, description and destination branch from local commits and the Jira key in the branch name, showing the write plan and asking `Proceed? [y/N]: ` before pushing or creating the PR.
- `bb-cli pipeline logs --failed [--pipeline <uuid>] [--raw]` wraps `diagnose_pipeline_failure` with human-friendly terminal output (`--raw` prints only the extracted log sections; `--output json` outputs the exact workflow data).
- Short aliases (`bb-cli pr list`, `pr view`, `pr merge`, `pipeline list`, `repo view`, singular group aliases such as `pipeline` and `repo`, and `workflow` for `wf`) appear in `--help` and shell completion without breaking any existing canonical command names.

See [Everyday commands](./docs/cli.md#everyday-commands).
