# docker buildx history merge

```text
docker buildx history merge [OPTIONS] FILE [FILE...]
```

<!---MARKER_GEN_START-->
Merge exported build records into one bundle

### Options

| Name             | Type     | Default | Description                              |
|:-----------------|:---------|:--------|:-----------------------------------------|
| `--builder`      | `string` |         | Override the configured builder instance |
| `-D`, `--debug`  | `bool`   |         | Enable debug logging                     |
| `-o`, `--output` | `string` |         | Output file path                         |


<!---MARKER_GEN_END-->

## Description

Combine bundles produced by `docker buildx history export`. Each input
can contain one or more records. The command runs offline, so you can merge
records after the builders that produced them have stopped.

Identical records appear once in the output. The merge fails if two different
records have the same build reference.

## Examples

### Merge records from independent builders

```console
docker buildx history merge -o combined.dockerbuild amd64.dockerbuild arm64.dockerbuild
```

Import the combined file into Docker Desktop to inspect each build. Omit
`--output` to write the bundle to standard output. When specified, the output
path must name a regular file or a new file.
