# buildx

```text
docker buildx [OPTIONS] COMMAND
```

<!---MARKER_GEN_START-->
Extended build capabilities with BuildKit

### Subcommands

| Name                                 | Description                                       |
|:-------------------------------------|:--------------------------------------------------|
| [`bake`](buildx_bake.md)             | Build from a file                                 |
| [`build`](buildx_build.md)           | Start a build                                     |
| [`create`](buildx_create.md)         | Create a new builder instance                     |
| [`dap`](buildx_dap.md)               | Start debug adapter protocol compatible debugger  |
| [`debug`](buildx_debug.md)           | Start debugger (EXPERIMENTAL)                     |
| [`dial-stdio`](buildx_dial-stdio.md) | Proxy current stdio streams to builder instance   |
| [`du`](buildx_du.md)                 | Disk usage                                        |
| [`history`](buildx_history.md)       | Commands to work on build records                 |
| [`imagetools`](buildx_imagetools.md) | Commands to work on images in registry            |
| [`inspect`](buildx_inspect.md)       | Inspect current builder instance                  |
| [`ls`](buildx_ls.md)                 | List builder instances                            |
| [`policy`](buildx_policy.md)         | Commands for working with build policies          |
| [`prune`](buildx_prune.md)           | Remove build cache                                |
| [`replay`](buildx_replay.md)         | Replay a build from its provenance (EXPERIMENTAL) |
| [`rm`](buildx_rm.md)                 | Remove one or more builder instances              |
| [`stop`](buildx_stop.md)             | Stop builder instance                             |
| [`use`](buildx_use.md)               | Set the current builder instance                  |
| [`version`](buildx_version.md)       | Show buildx version information                   |


### Options

| Name                    | Type     | Default | Description                              |
|:------------------------|:---------|:--------|:-----------------------------------------|
| [`--builder`](#builder) | `string` |         | Override the configured builder instance |
| `-D`, `--debug`         | `bool`   |         | Enable debug logging                     |


<!---MARKER_GEN_END-->

## Examples

### <a name="builder"></a> Override the configured builder instance (--builder)

You can also use the `BUILDX_BUILDER` environment variable.

### Enable the default policy

Set `BUILDX_DEFAULT_POLICY=1` to enable Buildx's built-in source policy. The
policy verifies signed tags for images managed by Docker, including BuildKit
builder images and Dockerfile frontends. Untagged digest references and images
outside the managed repositories are allowed unchanged. Tagged references
that also contain a digest still have their release identity verified.

### Scope local context shared keys to full directory paths

A local build context is a directory passed as the build context path or as an
additional context via `--build-context`. When syncing a local build context to
BuildKit, Buildx sends a shared key that lets BuildKit match and reuse
incremental file-sync state across builds.

By default, Buildx builds this key as `<basename>:<client-node-id>`, where
`<basename>` is the directory's final path component and `<client-node-id>` is a
random identifier stored per Buildx client configuration. This avoids sending
full local filesystem paths to the builder.

Set `BUILDX_SHARED_KEY_FULL_PATH=1` (or any truthy boolean accepted by
`strconv.ParseBool`) to scope shared keys for both default and named local build
contexts to their full directory path. Buildx resolves symlinks on the context
path, computes the SHA-256 digest of the canonical absolute path so the local
path is not sent to BuildKit, and appends `<client-node-id>`. For example, two
separate projects whose directories are both named `repo` receive distinct
sync keys automatically on the same client:

```console
$ BUILDX_SHARED_KEY_FULL_PATH=1 docker buildx build /path/to/project-a/repo
$ BUILDX_SHARED_KEY_FULL_PATH=1 docker buildx build /path/to/project-b/repo
```
