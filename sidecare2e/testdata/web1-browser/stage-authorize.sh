#!/usr/bin/env bash
set -euo pipefail
umask 077

if [[ $# != 3 ]]; then
    printf '%s\n' 'stage-authorize.sh BROWSER_STAGE MMM_CHECKOUT SDK_CHECKOUT' >&2
    exit 64
fi
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
mkdir -p -- "$1"
stage=$(realpath -e -- "$1")
if [[ -n $(find "$stage" -mindepth 1 -maxdepth 1 -print -quit) ]]; then
    printf '%s\n' 'The WEB-1 browser stage must be empty.' >&2
    exit 64
fi
mmm=$(realpath -e -- "$2")
sdk=$(realpath -e -- "$3")
mmm_revision=81899b1f224a671d88398bb195487c86ee0f2d7d
sdk_revision=a3048a4e77717748b332e9be2196970ffa82debe
work="$stage/browser"

mkdir -p -- "$work/sdk" "$stage/npm-tmp"
git -C "$mmm" archive "$mmm_revision" \
    ur.io/astro/package{,-lock}.json ur.io/astro/src/pages/authorize.astro \
    ur.io/astro/scripts/{check-authorize-csp,check-public-env,client-tla-guard}.mjs \
    ur.io/react/package{,-lock}.json ur.io/react/src | tar -xf - -C "$work"
(
    cd -- "$work"
    mount_source=ur.io/react/src/components/mountOauthConsent.jsx
    printf '%s  %s\n' c4bd233c9434e02321aa0d1f611ac946f95990e159e1b659f97a26dd1c6c367c "$mount_source" | sha256sum --check --status
    GIT_CEILING_DIRECTORIES="$stage" git apply --whitespace=error --include="$mount_source" "$recipe/authorize-dialog.patch"
    printf '%s  %s\n' e5efacddc649d0f36cb6d2faf5e60ac6f3f48e1ca0a29a80e15ecb1e2d166d9c "$mount_source" | sha256sum --check --status
)
mv -- "$work/ur.io/astro" "$work/ur.io/react" "$work/"
rmdir -- "$work/ur.io"
git -C "$sdk" archive "$sdk_revision" js/package.json js/src | tar -xf - -C "$work/sdk" --strip-components=1
install -m 0600 "$recipe/astro.config.mjs" "$work/astro/astro.config.mjs"
install -m 0600 "$recipe/browser-member.mjs" "$stage/"
read -r -a nss_flags <<<"$(pkg-config --cflags --libs nss)"
cc -std=c11 -Wall -Wextra -Werror "$recipe/trust-chromium-roots.c" "${nss_flags[@]}" -o "$stage/trust-chromium-roots"

export TMPDIR="$stage/npm-tmp"
export NODE_OPTIONS=--max-old-space-size=384
export npm_config_logs_max=0 npm_config_update_notifier=false
for package in astro react; do
    (cd -- "$work/$package" && npm ci --offline --omit=dev --ignore-scripts --no-audit --no-fund)
done

export ASTRO_TELEMETRY_DISABLED=1
export WEB1_FIXTURE_ISSUER=https://auth.web-fixture.example
export PUBLIC_SITE_URL="$WEB1_FIXTURE_ISSUER" PUBLIC_BUILD_ENV=fixture
export PUBLIC_WALLETCONNECT_PROJECT_ID=web1-offline-fixture
unset ALLOW_MISSING_PUBLIC_ENV PUBLIC_STRIPE_PUBLISHABLE_KEY
cd -- "$work/astro"
node node_modules/.bin/astro build
node scripts/check-authorize-csp.mjs dist
node --input-type=module -e '
    import { readdirSync, readFileSync } from "node:fs";
    const assets = "dist/_astro";
    const bundles = readdirSync(assets).filter((name) => name.endsWith(".js"));
    if (!bundles.some((name) => readFileSync(`${assets}/${name}`, "utf8").includes(process.env.WEB1_FIXTURE_ISSUER))) {
        throw new Error("the authorization bundle omitted the private fixture issuer");
    }'
find dist -type f -print0 | sort -z | xargs -0 sha256sum > "$stage/authorize-dist.sha256"
printf 'mmm %s\nsdk %s\nnode %s\n' "$mmm_revision" "$sdk_revision" "$(node --version)" > "$stage/frontend-source.txt"
(cd -- "$recipe" && sha256sum authorize-dialog.patch) >> "$stage/frontend-source.txt"
cd -- "$stage"
sha256sum browser-member.mjs trust-chromium-roots frontend-source.txt authorize-dist.sha256 \
    browser/astro/package-lock.json browser/react/package-lock.json > browser-inputs.sha256
find browser/astro/node_modules/{playwright,playwright-core} -type f -print0 | sort -z | xargs -0 sha256sum >> browser-inputs.sha256
printf 'WEB-1 browser assets staged in %s\n' "$stage"
