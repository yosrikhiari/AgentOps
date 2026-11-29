param(
  [string]$Image = "golang:1.26.11"
)
$ErrorActionPreference = "Stop"
$repo = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
docker run --rm -v "${repo}:/src" -w /src -e CGO_ENABLED=1 -e GOTOOLCHAIN=local $Image go test -race ./...
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
