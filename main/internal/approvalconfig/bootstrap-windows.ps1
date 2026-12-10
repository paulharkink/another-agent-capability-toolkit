$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
$nativeArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
$arch = switch ($nativeArch) {
  'AMD64' { 'amd64' }
  'ARM64' { 'arm64' }
  default { throw 'Unsupported Windows approval helper architecture' }
}
$root = Join-Path ([Environment]::GetFolderPath('LocalApplicationData')) 'aact'
$installed = Join-Path $root "releases/$version-windows-$arch/bin/aact.exe"
if (Test-Path -LiteralPath $installed -PathType Leaf) {
  [Console]::WriteLine($installed)
  return
}
$directory = Join-Path $root "approval-bin/$version-$arch"
$executable = Join-Path $directory 'aact.exe'
if (Test-Path -LiteralPath $executable -PathType Leaf) {
  [Console]::WriteLine($executable)
  return
}
[IO.Directory]::CreateDirectory($directory) | Out-Null
$work = Join-Path $directory ('.install-' + [Guid]::NewGuid().ToString('N'))
[IO.Directory]::CreateDirectory($work) | Out-Null
try {
  $name = "aact_${version}_windows_${arch}.zip"
  $base = "https://github.com/$owner/another-agent-capability-toolkit/releases/download/v$version"
  $archive = Join-Path $work $name
  $checksums = Join-Path $work 'checksums.txt'
  Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile $checksums -TimeoutSec 30
  $pattern = '^([a-fA-F0-9]{64})\s+' + [regex]::Escape($name) + '$'
  $match = Select-String -LiteralPath $checksums -Pattern $pattern | Select-Object -First 1
  if (-not $match) { throw 'Windows helper archive checksum unavailable' }
  Invoke-WebRequest -UseBasicParsing -Uri "$base/$name" -OutFile $archive -TimeoutSec 60
  $actual = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash
  if ($actual -ne $match.Matches[0].Groups[1].Value) { throw 'Windows helper archive checksum mismatch' }
  Add-Type -AssemblyName System.IO.Compression.FileSystem
  $zip = [IO.Compression.ZipFile]::OpenRead($archive)
  try {
    $entry = $zip.GetEntry('bin/aact.exe')
    if (-not $entry -or $entry.Length -gt 100MB) { throw 'Invalid Windows helper release archive' }
    $staged = Join-Path $work 'aact.exe'
    [IO.Compression.ZipFileExtensions]::ExtractToFile($entry, $staged)
  } finally { $zip.Dispose() }
  try {
    [IO.File]::Move($staged, $executable)
  } catch [IO.IOException] {
    if (-not (Test-Path -LiteralPath $executable -PathType Leaf)) { throw }
  }
  [Console]::WriteLine($executable)
} finally {
  Remove-Item -LiteralPath $work -Recurse -Force
}
