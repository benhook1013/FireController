# Contributing to FireController

Thanks for helping. Design feedback, bug reports, documentation fixes and code changes are all welcome. FireController is maintained by one person with AI agents doing much of the implementation, so small, focused changes with a clear reason are the easiest to take in.

## Branches

- `develop` is the working branch: the current app and the base for all work. Branch from `develop` and open pull requests against `develop`.
- `main` is the reviewed release line. `develop` reaches it in reviewed slices; do not open pull requests against `main`.

GitHub shows `main` by default, so pick `develop` in the branch menu (or when choosing the base of a pull request).

## Ways to help

- **Design and usability feedback.** Open an issue with the page or view, the screen width, a screenshot and what you would change. Sketches, mockups and before/after images are welcome; you do not need to write code.
- **Bug reports.** Say what you did, what you expected and what happened. Remove private data such as credentials, tokens and message text.
- **Pull requests.** For anything bigger than a small fix, open an issue first so the direction can be agreed before you spend time on it.

## Run the web app locally

The web app is a React and TypeScript single-page app in [`webapp/`](https://github.com/benhook1013/FireController/blob/develop/webapp/), built with Vite. In production it is embedded in the Go service `fcd`. For design work you run `fcd` for the API and the Vite dev server for the UI, which reloads styles and components as you save.

You need Linux, macOS or WSL with Go 1.27, Node.js 22.22 or newer, Make, `openssl`, `curl` and `jq`. For the race-enabled Go checks, also install a C compiler supported by cgo, such as GCC or Clang.

1. Clone the repository on `develop` and install the web app's dependencies:

   ```sh
   git clone --branch develop https://github.com/benhook1013/FireController.git
   cd FireController
   npm --prefix webapp ci --ignore-scripts --no-audit --no-fund
   ```

2. Build and start the service with a throwaway data directory. Keep it on `127.0.0.1:8080`, which the dev server expects:

   ```sh
   go build -o bin/fcd ./cmd/fcd
   DATA="${DATA:-$HOME/.local/share/firecontroller-dev}"
   ./bin/fcd --data-dir "$DATA" --listen 127.0.0.1:8080
   ```

3. In a second terminal, create a demo project and a sign-in credential for it. If you used a custom data directory in step 2, set `DATA` to the same absolute path in this terminal before running the block. The new terminal does not inherit the first terminal's shell variables. The project must point at a real public GitHub repository; this one works. If you repeat the same demo request, keep the existing token and idempotency key. Run with shell tracing off; the commands pass credentials to `curl` on stdin instead of in its arguments:

   ```sh
   DATA="${DATA:-$HOME/.local/share/firecontroller-dev}"
   ADMIN="$(cat "$DATA/bootstrap-admin.token")" || exit 1
   API=http://127.0.0.1:8080/api/v1
   PROJECT="$(printf 'Authorization: Bearer %s\n' "$ADMIN" |
     curl -fsS -H @- -H "Idempotency-Key: demo-project" \
     -H "Content-Type: application/json" \
     -d '{"name":"Demo","repository":"benhook1013/FireController"}' "$API/projects" |
     jq -er '.id | strings | select(length > 0)')" || exit 1
   if [ ! -e "$DATA/designer.token" ]; then
     (
       umask 077
       TMP_TOKEN="$(mktemp "$DATA/.designer.token.XXXXXX")" || exit 1
       trap 'rm -f "$TMP_TOKEN"' 0
       openssl rand -hex 32 > "$TMP_TOKEN" &&
         ln "$TMP_TOKEN" "$DATA/designer.token"
     ) || { printf '%s\n' 'Could not create designer.token; no credential was granted.' >&2; exit 1; }
   fi
   TOKEN="$(cat "$DATA/designer.token")" || exit 1
   if [ "${#TOKEN}" -ne 64 ] || ! printf '%s\n' "$TOKEN" | grep -Eq '^[0-9a-f]{64}$'; then
     printf '%s\n' 'designer.token is incomplete or invalid; no credential was granted.' >&2
     exit 1
   fi
   HASH="$(printf '%s' "$TOKEN" | openssl dgst -sha256)" || exit 1
   HASH="${HASH##* }"
   printf 'Authorization: Bearer %s\n' "$ADMIN" |
     curl -fsS -H @- -H "Idempotency-Key: demo-credential" \
     -H "Content-Type: application/json" \
     -d "{\"token_sha256\":\"$HASH\",\"permissions\":[\"manage\"]}" \
     "$API/projects/$PROJECT/credentials"
   ```

4. In the same terminal, optionally add a worker and a job so the pages have something to show. The first request saves the returned worker ID for the job request:

   ```sh
   TOKEN="$(cat "$DATA/designer.token")" || exit 1
   WORKER="$(printf 'Authorization: Bearer %s\n' "$TOKEN" |
     curl -fsS -H @- -H "Idempotency-Key: demo-worker" \
     -H "Content-Type: application/json" -d '{"name":"Builder"}' \
     "$API/projects/$PROJECT/workers" |
     jq -er '.id | strings | select(length > 0)')" || exit 1
   printf 'Authorization: Bearer %s\n' "$TOKEN" |
     curl -fsS -H @- -H "Idempotency-Key: demo-job" \
     -H "X-FC-Worker: $WORKER" -H "Content-Type: application/json" \
     -d "{\"title\":\"Sample job\",\"brief\":\"Some text to style.\",\"worker_id\":\"$WORKER\"}" \
     "$API/projects/$PROJECT/jobs"
   ```

5. Start the dev server and open [http://localhost:5173](http://localhost:5173):

   ```sh
   (cd webapp && ./node_modules/.bin/vite)
   ```

   At the root sign-in form, enter the contents of `$DATA/designer.token` as the credential. On `develop`, it opens the first project available to that credential. If the form shows **Project ID**, enter the project ID saved in `$PROJECT` in step 3 as well. Each idempotency key belongs to one request, so use new keys if you change a request.

To see the app exactly as it ships, stop `fcd`, run `make build` (it builds the web app into the service), start `./bin/fcd` again with the same flags and open [http://127.0.0.1:8080](http://127.0.0.1:8080).

## Where the UI lives

- [`webapp/src/`](https://github.com/benhook1013/FireController/blob/develop/webapp/src/) holds every page and component. [`App.tsx`](https://github.com/benhook1013/FireController/blob/develop/webapp/src/App.tsx) sets up the routes and [`workspace.tsx`](https://github.com/benhook1013/FireController/blob/develop/webapp/src/workspace.tsx) the signed-in shell; most views are named after their page, such as [`delivery.tsx`](https://github.com/benhook1013/FireController/blob/develop/webapp/src/delivery.tsx), [`review-workspace.tsx`](https://github.com/benhook1013/FireController/blob/develop/webapp/src/review-workspace.tsx) and [`public-site.tsx`](https://github.com/benhook1013/FireController/blob/develop/webapp/src/public-site.tsx).
- Styles are plain CSS files next to the components. From your `develop` checkout, run `npm --prefix webapp run format` before committing CSS or TypeScript changes. The reviewed `main` branch does not provide this script. [`styles.css`](https://github.com/benhook1013/FireController/blob/develop/webapp/src/styles.css) has the base layout and typography; files such as [`delivery.css`](https://github.com/benhook1013/FireController/blob/develop/webapp/src/delivery.css) and [`review-queue.css`](https://github.com/benhook1013/FireController/blob/develop/webapp/src/review-queue.css) cover one area each.
- Colours come from `--fc-*` custom properties with the default red fire palette as fallbacks. Projects can override the palette in **Settings**; the reference values live in [`internal/presentationmodel/defaults.json`](https://github.com/benhook1013/FireController/blob/develop/internal/presentationmodel/defaults.json) and overrides must keep text contrast at 4.5:1 or better. See [project presentation](https://github.com/benhook1013/FireController/blob/develop/docs/project-presentation.md).
- Check both a desktop width and a phone width (about 390px) for any layout change.

The [browser guide](https://github.com/benhook1013/FireController/blob/develop/docs/browser-guide.md) describes each page and its behaviour, and the [browser design](https://github.com/benhook1013/FireController/blob/develop/docs/browser.md) records the intended target.

## Checks

Before opening a pull request that changes the web app, run this from your `develop` checkout. It checks formatting and types, then runs unit tests. The same command on `main` checks types and runs unit tests only:

```sh
npm --prefix webapp run check
```

For documentation changes, install the root dependencies once and run the Markdown and link checks:

```sh
npm ci --ignore-scripts --no-audit --no-fund
npm run docs:check
```

For Go changes, run `make test`; the [development guide](https://github.com/benhook1013/FireController/blob/develop/docs/development.md) covers the full checks. CI runs everything on each pull request, and a maintainer approves the first CI run for a new contributor.

## Pull requests

1. Fork the repository, then create a branch from `develop`.
2. Keep each pull request to one change, with a short description of what changed and why. For visual changes, include before and after screenshots at desktop and phone widths.
3. Open the pull request against `develop`.
4. The maintainer reviews it, sometimes with automated review, and merges it. Changes then reach `main` with the next reviewed release slice.

Write documentation as unwrapped paragraphs with repository-relative links, and keep each topic in one owning document, linked from elsewhere. AI agents working in this repository also follow [AGENTS.md](https://github.com/benhook1013/FireController/blob/develop/AGENTS.md).

By contributing you agree that your contribution is licensed under the project's [Apache-2.0 license](LICENSE).
