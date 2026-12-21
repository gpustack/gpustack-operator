"""Stage B tag_promotion staging for the router auto-sync domain.

promote_stage_b_files reads the preflight report's stage_b_flags, defaults
and targets, rewrites the settings default and the settings reference row in
the staged copies, replaces exact quoted image literals in the staged test
copies, and stages the golden-render fixtures whose rendered image line
rolled. It prints one repo-relative path per staged golden fixture, for the
preflight's COMMIT_PATHS list.

The golden fixtures render the settings-derived images, so a promotion rolls
the image lines in the staged copies; a fixture without a matching line
stages no diff, and renderer drift beyond the image lines surfaces as a CI
failure instead of being silently re-recorded.
"""

import json
import os
import re

GOLDEN_REL_DIR = "pkg/worker/controllers/worker/testdata/golden-render"


def update_value_go(text: str, var_name: str, new_img: str) -> str:
    pat = re.compile(
        rf'({re.escape(var_name)}\s*=\s*settings\.NewEditable\([^)]*?setting\.InitializeFromEnv\(")([^"]+)("\))',
        re.DOTALL,
    )
    out, n = pat.subn(rf'\g<1>{new_img}\g<3>', text, count=1)
    if n != 1:
        raise SystemExit(f"FAIL: could not update {var_name} in value.go")
    return out


def update_settings_md(text: str, key: str, new_img: str) -> str:
    pat = re.compile(
        rf'^(\| `{re.escape(key)}`<br/>.*?<br/>Default: `)([^`]+)(`)',
        re.MULTILINE,
    )
    out, n = pat.subn(rf'\g<1>{new_img}\g<3>', text, count=1)
    if n != 1:
        raise SystemExit(f"FAIL: could not update {key} in settings.md")
    return out


def replace_exact_image_literals(path: str, pairs) -> None:
    if not os.path.isfile(path) or not pairs:
        return
    with open(path, "r", encoding="utf-8") as f:
        txt = f.read()
    changed = False
    for old_img, new_img in pairs:
        if old_img and new_img and old_img != new_img and f'"{old_img}"' in txt:
            txt = txt.replace(f'"{old_img}"', f'"{new_img}"')
            changed = True
    if changed:
        with open(path, "w", encoding="utf-8") as f:
            f.write(txt)


def stage_golden_fixtures(golden_src_dir: str, golden_dst_dir: str, pairs) -> list:
    """Stage the golden fixtures whose rendered image lines rolled.

    Returns the repo-relative paths of the staged fixtures.
    """
    staged = []
    if not pairs or not os.path.isdir(golden_src_dir):
        return staged
    os.makedirs(golden_dst_dir, exist_ok=True)
    for name in sorted(os.listdir(golden_src_dir)):
        if not name.endswith((".yaml", ".yml")):
            continue
        src_path = os.path.join(golden_src_dir, name)
        with open(src_path, "r", encoding="utf-8") as f:
            txt = f.read()
        new_txt = txt
        for old_img, new_img in pairs:
            if old_img and new_img and old_img != new_img:
                # Anchor to the end of the image line: a bare substring replace
                # would also rewrite a longer ref sharing this prefix
                # (foo:v1 -> foo:v2 corrupting foo:v1.0-rc1 into foo:v2.0-rc1).
                new_txt = re.sub(
                    rf"(image: {re.escape(old_img)})(?=\s|$)",
                    rf"image: {new_img}",
                    new_txt,
                )
        if new_txt != txt:
            with open(os.path.join(golden_dst_dir, name), "w", encoding="utf-8") as f:
                f.write(new_txt)
            staged.append(f"{GOLDEN_REL_DIR}/{name}")
    return staged


def promote_stage_b_files(argv) -> None:
    """Apply one Stage B promotion to the staged tree.

    argv: report.json, staged value.go, staged settings.md, staged
    value_test.go, staged model_deployment_router_test.go, staged
    model_deployment_render_test.go, golden source dir, golden staged dir.
    """
    rep_p, vg_p, sm_p, vt_p, rt_p, rn_p, golden_src, golden_dst = argv[0:8]
    with open(rep_p, "r", encoding="utf-8") as f:
        rep = json.load(f)

    sb = rep.get("stage_b_flags") or {}
    defaults = rep.get("defaults") or {}
    targets = rep.get("targets") or {}

    with open(vg_p, "r", encoding="utf-8") as f:
        vg_txt = f.read()
    with open(sm_p, "r", encoding="utf-8") as f:
        sm_txt = f.read()

    router_pairs = []
    sidecar_pairs = []
    if sb.get("router"):
        vg_txt = update_value_go(vg_txt, "ModelDeploymentRouterImage", targets["router_image"])
        sm_txt = update_settings_md(sm_txt, "model-deployment-router-image", targets["router_image"])
        router_pairs.append((defaults.get("router_image", ""), targets["router_image"]))
    if sb.get("proxy"):
        vg_txt = update_value_go(vg_txt, "ModelDeploymentRouterProxyImage", targets["proxy_image"])
        sm_txt = update_settings_md(sm_txt, "model-deployment-router-proxy-image", targets["proxy_image"])
        router_pairs.append((defaults.get("proxy_image", ""), targets["proxy_image"]))
    if sb.get("sidecar"):
        vg_txt = update_value_go(vg_txt, "ModelDeploymentRoutingSidecarImage", targets["sidecar_image"])
        sm_txt = update_settings_md(sm_txt, "model-deployment-routing-sidecar-image", targets["sidecar_image"])
        sidecar_pairs.append((defaults.get("sidecar_image", ""), targets["sidecar_image"]))

    with open(vg_p, "w", encoding="utf-8") as f:
        f.write(vg_txt)
    with open(sm_p, "w", encoding="utf-8") as f:
        f.write(sm_txt)

    replace_exact_image_literals(vt_p, router_pairs + sidecar_pairs)
    replace_exact_image_literals(rt_p, router_pairs)
    replace_exact_image_literals(rn_p, sidecar_pairs)
    for rel in stage_golden_fixtures(golden_src, golden_dst, router_pairs + sidecar_pairs):
        print(rel)
