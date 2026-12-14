# Skills data plane

The skills data plane serves mounted skill content using the MCP skills extension.

## Run locally

```sh
make build-skills
./bin/skills-server \
  --skills-dir ./internal/skills/testdata/collection \
  --name sre-skills \
  --server-version preview \
  --instructions "Discover and use the SRE skills published by this server."
```

The default listen address is `:8080`. Endpoints are:

- `/mcp`: stateless Streamable HTTP MCP endpoint.
- `/healthz`: liveness check.
- `/readyz`: readiness check, available once startup loading has completed.

The executable uses the repository's Zap-backed logging and accepts `--zap-*`
flags. It handles SIGTERM and allows in-flight requests to finish during shutdown.

## Mount layout

Each `--skills-dir` names a collection root. Repeat the flag for multiple mounts.
When omitted, it defaults to `/skills`.

```text
/skills/
  diagnose-pods/
    SKILL.md
    scripts/
      diagnose.sh
    references/
      pod-guide.md
```

Only immediate child directories containing `SKILL.md` are discovered as skills.
Supporting files are included recursively, including nested skill files. The name
declared in frontmatter determines the skill's URI, for example
`skill://diagnose-pods/SKILL.md`, independently of its directory name.

Content is loaded into memory at startup. Manifests contain file sizes and SHA-256
digests; `resources/read` serves that same snapshot. Restart the process to pick up
changed mounts. Scripts are served as content, not executed by the server.

## Control-plane configuration

`MCPSkillServer.spec.mcp` defines the server's advertised presentation:

| CR field | Data-plane argument |
| --- | --- |
| `mcp.name` | `--name` |
| `mcp.version` | `--server-version` |
| `mcp.instructions` | `--instructions` |

`mcp.version` is an opaque implementation version, not the negotiated MCP protocol
version. The CRD defaults it to `0.0.0` and supplies default client instructions.
The intended controller fallback for an omitted name is the CR's `metadata.name`.

Controller integration is a follow-up: the controller will resolve collection
references, apply skill selection, check composition conflicts, assemble mounts,
and pass the resolved configuration as arguments. The data plane does not read
Kubernetes resources. Shared filesystem loading lives in `internal/skills`; MCP
registration and HTTP serving live in `internal/skillsserver`.

## Build the image

```sh
make docker-build-skills SKILLS_IMG=localhost/mcp-skills:dev
docker run --rm -p 8080:8080 \
  --mount "type=bind,src=$PWD/internal/skills/testdata/collection,dst=/skills,readonly" \
  localhost/mcp-skills:dev --name sre-skills --server-version preview
```

`Dockerfile.skills` builds a static Go binary and runs it in the same nonroot
distroless base used by the operator. Skill content is supplied through mounts.
