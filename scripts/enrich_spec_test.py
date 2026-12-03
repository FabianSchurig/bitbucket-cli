import json
import tempfile
import unittest
from pathlib import Path

import scripts.enrich_spec as enrich_spec


class ApplyRequestBodyPatchesTests(unittest.TestCase):
    def _spec_with_component(self, post_op: dict) -> dict:
        return {
            "paths": {
                "/workspaces/{workspace}/projects": {"post": post_op},
            },
            "components": {
                "requestBodies": {
                    "project": {
                        "content": {
                            "application/json": {
                                "schema": {"$ref": "#/components/schemas/project"}
                            }
                        }
                    }
                }
            },
        }

    def test_injects_missing_body_from_component(self):
        spec = self._spec_with_component({"operationId": "createAProjectInAWorkspace"})
        applied = enrich_spec.apply_request_body_patches(spec)
        self.assertEqual(applied, 1)
        rb = spec["paths"]["/workspaces/{workspace}/projects"]["post"]["requestBody"]
        self.assertEqual(rb, {"$ref": "#/components/requestBodies/project"})

    def test_does_not_overwrite_existing_body(self):
        existing = {"content": {"application/json": {"schema": {"type": "object"}}}}
        spec = self._spec_with_component(
            {"operationId": "createAProjectInAWorkspace", "requestBody": existing}
        )
        applied = enrich_spec.apply_request_body_patches(spec)
        self.assertEqual(applied, 0)
        self.assertEqual(
            spec["paths"]["/workspaces/{workspace}/projects"]["post"]["requestBody"],
            existing,
        )

    def test_skips_when_referenced_component_absent(self):
        # No components/requestBodies/project — must not create a dangling ref.
        spec = {
            "paths": {
                "/workspaces/{workspace}/projects": {
                    "post": {"operationId": "createAProjectInAWorkspace"}
                }
            },
            "components": {"requestBodies": {}},
        }
        applied = enrich_spec.apply_request_body_patches(spec)
        self.assertEqual(applied, 0)
        self.assertNotIn(
            "requestBody",
            spec["paths"]["/workspaces/{workspace}/projects"]["post"],
        )

    def test_injects_inline_body_when_schema_ref_resolves(self):
        # Branching-model style: inline requestBody referencing a schema that
        # exists -> injected.
        path = "/repositories/{workspace}/{repo_slug}/branching-model/settings"
        spec = {
            "paths": {path: {"put": {"operationId": "updateTheBranchingModelConfigForARepository"}}},
            "components": {
                "schemas": {"branching_model_settings": {"type": "object"}},
                "requestBodies": {},
            },
        }
        applied = enrich_spec.apply_request_body_patches(spec)
        self.assertEqual(applied, 1)
        rb = spec["paths"][path]["put"]["requestBody"]
        self.assertEqual(
            rb["content"]["application/json"]["schema"]["$ref"],
            "#/components/schemas/branching_model_settings",
        )

    def test_skips_inline_body_when_schema_ref_missing(self):
        # Same operation but the referenced schema is absent -> skipped, no
        # dangling reference introduced.
        path = "/repositories/{workspace}/{repo_slug}/branching-model/settings"
        spec = {
            "paths": {path: {"put": {"operationId": "updateTheBranchingModelConfigForARepository"}}},
            "components": {"schemas": {}, "requestBodies": {}},
        }
        applied = enrich_spec.apply_request_body_patches(spec)
        self.assertEqual(applied, 0)
        self.assertNotIn("requestBody", spec["paths"][path]["put"])


class OperationIdLockTests(unittest.TestCase):
    """The lockfile is what keeps CLI command and MCP tool names stable."""

    def _spec(self) -> dict:
        return {
            "paths": {
                "/workspaces": {"get": {"summary": "List workspaces for user"}},
                "/user/workspaces": {
                    "get": {"summary": "List workspaces for the current user"}
                },
            }
        }

    def test_locked_ids_win_over_derived_ones(self):
        spec = self._spec()
        lock = {"get /user/workspaces": "getUserWorkspaces"}
        count, updated = enrich_spec.assign_operation_ids(spec, lock)

        self.assertEqual(count, 2)
        self.assertEqual(
            spec["paths"]["/user/workspaces"]["get"]["operationId"],
            "getUserWorkspaces",
        )
        self.assertEqual(updated["get /workspaces"], "listWorkspacesForUser")

    def test_vanished_operation_keeps_its_id_reserved(self):
        # Regression for the schema-sync failure: Atlassian dropped
        # GET /user/permissions/workspaces, and GET /user/workspaces inherited
        # its id, renaming a shipped CLI command. The reserved lock entry must
        # prevent that even though the operation is gone from the spec.
        spec = {
            "paths": {
                "/user/workspaces": {
                    "get": {"summary": "List workspaces for the current user"}
                }
            }
        }
        lock = {
            "get /user/permissions/workspaces": "listWorkspacesForTheCurrentUser",
        }
        _, updated = enrich_spec.assign_operation_ids(spec, lock)

        oid = spec["paths"]["/user/workspaces"]["get"]["operationId"]
        self.assertNotEqual(oid, "listWorkspacesForTheCurrentUser")
        self.assertEqual(oid, "getUserWorkspaces")
        self.assertEqual(
            updated["get /user/permissions/workspaces"],
            "listWorkspacesForTheCurrentUser",
        )

    def test_ids_are_independent_of_spec_ordering(self):
        forward = self._spec()
        reverse = {"paths": dict(reversed(list(self._spec()["paths"].items())))}

        _, lock_forward = enrich_spec.assign_operation_ids(forward, {})
        _, lock_reverse = enrich_spec.assign_operation_ids(reverse, {})

        self.assertEqual(lock_forward, lock_reverse)

    def test_colliding_summaries_fall_back_to_path_slug(self):
        spec = {
            "paths": {
                "/a/activity": {"get": {"summary": "List activity"}},
                "/b/activity": {"get": {"summary": "List activity"}},
            }
        }
        _, updated = enrich_spec.assign_operation_ids(spec, {})

        self.assertEqual(len(set(updated.values())), 2)
        self.assertIn("getBActivity", updated.values())

    def test_lock_roundtrip(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            lock_path = Path(temp_dir) / "operation-ids.json"
            self.assertEqual(enrich_spec.load_lock(lock_path), {})

            enrich_spec.write_lock({"b": "2", "a": "1"}, lock_path)
            self.assertEqual(enrich_spec.load_lock(lock_path), {"a": "1", "b": "2"})
            # Sorted on disk so the committed lockfile stays diff-stable.
            self.assertLess(
                lock_path.read_text().index('"a"'),
                lock_path.read_text().index('"b"'),
            )

    def test_malformed_lock_is_rejected(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            lock_path = Path(temp_dir) / "operation-ids.json"
            lock_path.write_text("[]")
            with self.assertRaises(ValueError):
                enrich_spec.load_lock(lock_path)

    def test_invalid_lock_entries_are_rejected(self):
        invalid = [
            {"": "id"},
            {"get /foo": None},
            {"get /foo": 42},
            {"get /foo": ""},
            {"get /foo": "   "},
        ]
        with tempfile.TemporaryDirectory() as temp_dir:
            for index, value in enumerate(invalid):
                lock_path = Path(temp_dir) / f"operation-ids-{index}.json"
                lock_path.write_text(json.dumps(value))
                with self.subTest(value=value), self.assertRaises(ValueError):
                    enrich_spec.load_lock(lock_path)

    def test_duplicate_lock_ids_are_rejected(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            lock_path = Path(temp_dir) / "operation-ids.json"
            lock_path.write_text(
                '{"get /foo": "sameId", "get /bar": "sameId"}'
            )
            with self.assertRaises(ValueError):
                enrich_spec.load_lock(lock_path)


ENV_CHANGES_PATH = "/repositories/{workspace}/{repo_slug}/environments/{environment_uuid}/changes"
SRC_PATH = "/repositories/{workspace}/{repo_slug}/src"


class DeploymentEnvironmentPatchTests(unittest.TestCase):
    def _spec(self, env_props: dict, changes_op: dict) -> dict:
        return {
            "paths": {ENV_CHANGES_PATH: {"post": changes_op}},
            "components": {
                "schemas": {
                    "object": {"type": "object"},
                    "deployment_environment": {
                        "allOf": [
                            {"$ref": "#/components/schemas/object"},
                            {"type": "object", "properties": env_props},
                        ]
                    },
                }
            },
        }

    def test_update_gets_flat_body_and_change_envelope(self):
        spec = self._spec({"name": {"type": "string"}}, {"operationId": "updateEnvironmentForRepository"})
        enrich_spec.apply_request_body_patches(spec)
        enrich_spec.apply_operation_extension_patches(spec)
        op = spec["paths"][ENV_CHANGES_PATH]["post"]
        self.assertEqual(
            op["requestBody"]["content"]["application/json"]["schema"],
            {"$ref": "#/components/schemas/deployment_environment"},
        )
        self.assertEqual(op["x-bb-body-envelope"], "change")

    def test_existing_extension_is_not_overridden(self):
        spec = self._spec({}, {"operationId": "u", "x-bb-body-envelope": "custom"})
        self.assertEqual(enrich_spec.apply_operation_extension_patches(spec), 0)
        self.assertEqual(spec["paths"][ENV_CHANGES_PATH]["post"]["x-bb-body-envelope"], "custom")

    def test_src_upload_is_marked_multipart(self):
        spec = {"paths": {SRC_PATH: {"post": {"operationId": "createACommitByUploadingAFile"}}}}
        enrich_spec.apply_operation_extension_patches(spec)
        self.assertIs(spec["paths"][SRC_PATH]["post"]["x-bb-multipart-files"], True)

    def test_missing_properties_are_added_to_inline_allof_member(self):
        spec = self._spec({"name": {"type": "string"}}, {"operationId": "u"})
        applied = enrich_spec.apply_schema_property_patches(spec)
        props = spec["components"]["schemas"]["deployment_environment"]["allOf"][1]["properties"]
        self.assertEqual(applied, len(enrich_spec.SCHEMA_PROPERTY_PATCHES["deployment_environment"]))
        self.assertEqual(props["environment_type"]["properties"]["name"]["type"], "string")
        self.assertIn("admin_only", props["restrictions"]["properties"])
        self.assertEqual(props["name"], {"type": "string"})

    def test_published_properties_win(self):
        published = {"type": "object", "description": "published by Atlassian"}
        spec = self._spec({"environment_type": published}, {"operationId": "u"})
        enrich_spec.apply_schema_property_patches(spec)
        props = spec["components"]["schemas"]["deployment_environment"]["allOf"][1]["properties"]
        self.assertEqual(props["environment_type"], published)


class SchemaExtensionPatchTests(unittest.TestCase):
    def test_pullrequest_gets_view_presets(self):
        spec = {"components": {"schemas": {"pullrequest": {"allOf": []}}}}
        self.assertEqual(enrich_spec.apply_schema_extension_patches(spec), 1)
        view = spec["components"]["schemas"]["pullrequest"]["x-bb-view"]
        self.assertEqual(view["concise"][:2], ["id", "title"])
        self.assertTrue(set(view["concise"]) <= set(view["detailed"]))

    def test_published_extension_wins(self):
        spec = {"components": {"schemas": {"pullrequest": {"x-bb-view": {"concise": ["id"]}}}}}
        self.assertEqual(enrich_spec.apply_schema_extension_patches(spec), 0)
        self.assertEqual(spec["components"]["schemas"]["pullrequest"]["x-bb-view"], {"concise": ["id"]})

    def test_missing_schema_is_skipped(self):
        self.assertEqual(enrich_spec.apply_schema_extension_patches({"components": {"schemas": {}}}), 0)

    def test_view_presets_are_consistent(self):
        views = {name: ext["x-bb-view"] for name, ext in enrich_spec.SCHEMA_EXTENSION_PATCHES.items()}
        views.update({f"{m} {p}": ext["x-bb-view"]
                      for (m, p), ext in enrich_spec.OPERATION_EXTENSION_PATCHES.items() if "x-bb-view" in ext})
        for name, view in views.items():
            with self.subTest(name):
                self.assertLessEqual(set(view), {"concise", "detailed", "id", "full_text"})
                self.assertLessEqual(set(view["concise"]), set(view["detailed"]))
                self.assertLessEqual(set(view.get("full_text", [])), set(view["concise"]))
                for key in ("concise", "detailed"):
                    self.assertEqual(len(view[key]), len(set(view[key])), f"{key} repeats a field")

    def test_pr_operations_without_response_schema_get_views(self):
        commits = "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/commits"
        diffstat = "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/diffstat"
        spec = {"paths": {commits: {"get": {"operationId": "c"}}, diffstat: {"get": {"operationId": "d"}}}}
        enrich_spec.apply_operation_extension_patches(spec)
        self.assertEqual(spec["paths"][commits]["get"]["x-bb-view"]["id"], ["hash"])
        self.assertEqual(spec["paths"][diffstat]["get"]["x-bb-view"]["id"], ["new.path", "old.path"])

    def test_comment_text_is_never_cut(self):
        view = enrich_spec.SCHEMA_EXTENSION_PATCHES["pullrequest_comment"]["x-bb-view"]
        self.assertEqual(view["full_text"], ["content.raw"])


MERGE_PATH = "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/merge"
DECLINE_PATH = "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/decline"


class RiskPatchTests(unittest.TestCase):
    def test_merge_and_decline_are_destructive(self):
        spec = {"paths": {
            MERGE_PATH: {"post": {"operationId": "mergeAPullRequest"}},
            DECLINE_PATH: {"post": {"operationId": "declineAPullRequest"}},
        }}
        self.assertEqual(enrich_spec.apply_risk_patches(spec), 2)
        self.assertEqual(spec["paths"][MERGE_PATH]["post"]["x-bb-risk"], "destructive")
        self.assertEqual(spec["paths"][DECLINE_PATH]["post"]["x-bb-risk"], "destructive")

    def test_published_risk_is_not_overridden(self):
        spec = {"paths": {MERGE_PATH: {"post": {"operationId": "m", "x-bb-risk": "write"}}}}
        self.assertEqual(enrich_spec.apply_risk_patches(spec), 0)
        self.assertEqual(spec["paths"][MERGE_PATH]["post"]["x-bb-risk"], "write")

    def test_missing_operations_are_skipped(self):
        self.assertEqual(enrich_spec.apply_risk_patches({"paths": {}}), 0)

    def test_every_patch_names_a_known_tier(self):
        for key, tier in enrich_spec.RISK_PATCHES.items():
            self.assertIn(tier, enrich_spec.RISK_TIERS, key)


if __name__ == "__main__":
    unittest.main()
