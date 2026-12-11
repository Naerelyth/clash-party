import { execFileSync } from 'child_process'
import fs from 'fs'
import path from 'path'
import { pathToFileURL } from 'url'

const ELF_MACHINE = {
  x64: 62, // EM_X86_64
  ia32: 3, // EM_386
  arm64: 183 // EM_AARCH64
}

const GO_ARCH_MAP = {
  x64: 'amd64',
  arm64: 'arm64',
  ia32: '386'
}

export function assertElfMachine(filePath, targetArch) {
  const fd = fs.openSync(filePath, 'r')
  const header = Buffer.alloc(20)
  try {
    const bytesRead = fs.readSync(fd, header, 0, 20, 0)
    if (bytesRead < 20) {
      throw new Error(`truncated ELF header in: ${filePath}`)
    }
  } finally {
    fs.closeSync(fd)
  }
  if (header.toString('ascii', 0, 4) !== '\x7fELF') {
    throw new Error(`not a valid ELF file: ${filePath}`)
  }
  const machine = header.readUInt16LE(18)
  const expected = ELF_MACHINE[targetArch]
  if (expected !== undefined && machine !== expected) {
    throw new Error(
      `architecture mismatch for "${filePath}": expected ${targetArch} (ELF machine ${expected}), got ${machine}`
    )
  }
}

export function buildLinuxHelper({
  cwd = process.cwd(),
  targetArch = process.arch,
  strict = Boolean(process.env.CI)
} = {}) {
  const goArch = GO_ARCH_MAP[targetArch]
  if (!goArch) {
    throw new Error(`unsupported Linux helper architecture: ${targetArch}`)
  }

  try {
    execFileSync('go', ['version'], { stdio: 'ignore' })
  } catch (error) {
    if (!strict && error && error.code === 'ENOENT') {
      console.warn('[WARN]: Go toolchain not found, skipping clash-party-helper build')
      return
    }
    throw new Error('Go toolchain is required to build clash-party-helper')
  }

  const pkg = JSON.parse(fs.readFileSync(path.join(cwd, 'package.json'), 'utf-8'))
  const helperSrcDir = path.join(cwd, 'services', 'helper')
  const outDir = path.join(cwd, 'extra', 'helper')
  const targetPath = path.join(outDir, 'clash-party-helper')

  fs.mkdirSync(outDir, { recursive: true })
  if (fs.existsSync(targetPath)) {
    fs.rmSync(targetPath)
  }

  execFileSync(
    'go',
    ['build', '-trimpath', `-ldflags=-s -w -X main.version=${pkg.version}`, '-o', targetPath, '.'],
    {
      cwd: helperSrcDir,
      env: {
        ...process.env,
        CGO_ENABLED: '0',
        GOOS: 'linux',
        GOARCH: goArch
      },
      stdio: 'inherit'
    }
  )

  fs.chmodSync(targetPath, 0o755)
  assertElfMachine(targetPath, targetArch)
  process.stdout.write(`[INFO]: clash-party-helper (${targetArch}) finished\n`)
}

if (process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href) {
  const argArch = process.argv[2]?.replace(/^--/, '') || process.env.npm_config_arch || process.arch
  buildLinuxHelper({ targetArch: argArch, strict: true })
}
