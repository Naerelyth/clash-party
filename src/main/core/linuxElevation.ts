import { execFile, spawn } from 'child_process'
import { createHash, randomUUID } from 'crypto'
import { existsSync } from 'fs'
import { lstat, readFile, realpath } from 'fs/promises'
import path from 'path'
import { promisify } from 'util'
import { createWindow, mainWindow, showMainWindow } from '../window'

const execFilePromise = promisify(execFile)

const SYSTEM_BIN_DIRS = ['/usr/sbin', '/sbin', '/usr/bin', '/bin']
const REQUIRED_LINUX_CAPS = ['cap_net_admin', 'cap_net_bind_service', 'cap_net_raw'] as const
const SETCAP_SPEC = 'cap_net_admin,cap_net_raw,cap_net_bind_service=+ep'
const PKEXEC_TIMEOUT_MS = 120000
const SUDO_TIMEOUT_MS = 60000

export const BLESSED_SPECIFIC_CORE_DIR = '/var/lib/clash-party/cores'
export const BLESSED_SPECIFIC_CORE_PATH = `${BLESSED_SPECIFIC_CORE_DIR}/mihomo-specific`

const sha256StatCache = new Map<string, { sig: string; sha256: string }>()

export class ElevationCancelledError extends Error {
  constructor(message = 'Authentication cancelled') {
    super(message)
    this.name = 'ElevationCancelledError'
  }
}

export function isElevationCancelledError(error: unknown): boolean {
  return (
    error instanceof ElevationCancelledError ||
    (error instanceof Error &&
      (error.name === 'ElevationCancelledError' ||
        error.message.includes('Authentication cancelled')))
  )
}

export interface SudoPasswordPromptRequest {
  requestId: string
  command: string
}

type SudoPasswordPromptHandler = (request: SudoPasswordPromptRequest) => Promise<string | null>

const pendingSudoPrompts = new Map<string, (password: string | null) => void>()
let customPromptHandler: SudoPasswordPromptHandler | null = null

export function setSudoPasswordPromptHandler(handler: SudoPasswordPromptHandler | null): void {
  customPromptHandler = handler
}

export function submitSudoPassword(requestId: string, password: string | null): boolean {
  if (typeof requestId !== 'string' || (password !== null && typeof password !== 'string')) {
    return false
  }
  const resolve = pendingSudoPrompts.get(requestId)
  if (!resolve) return false
  pendingSudoPrompts.delete(requestId)
  resolve(password)
  return true
}

async function defaultSudoPasswordPrompt(
  request: SudoPasswordPromptRequest
): Promise<string | null> {
  if (!mainWindow || mainWindow.isDestroyed()) {
    try {
      await createWindow()
    } catch {
      return null
    }
  }
  const win = mainWindow
  if (!win || win.isDestroyed()) {
    return null
  }
  showMainWindow()

  return new Promise<string | null>((resolve) => {
    const cleanup = (): void => {
      clearTimeout(timer)
      win.off('closed', onWindowGone)
      if (!win.isDestroyed()) {
        win.webContents.off('render-process-gone', onWindowGone)
      }
    }

    const settle = (password: string | null): void => {
      pendingSudoPrompts.delete(request.requestId)
      cleanup()
      resolve(password)
    }

    const onWindowGone = (): void => {
      settle(null)
    }

    const timer = setTimeout(() => {
      settle(null)
    }, SUDO_TIMEOUT_MS + 5000)

    pendingSudoPrompts.set(request.requestId, settle)
    win.once('closed', onWindowGone)
    win.webContents.once('render-process-gone', onWindowGone)
    win.webContents.send('sudoPasswordPrompt', request)
  })
}

export function resolveSystemBinary(name: string): string {
  for (const dir of SYSTEM_BIN_DIRS) {
    const candidate = path.join(dir, name)
    if (existsSync(candidate)) {
      return candidate
    }
  }
  return name
}

function extractExitCode(error: unknown): number | string | undefined {
  if (error && typeof error === 'object' && 'code' in error) {
    return (error as { code?: number | string }).code
  }
  return undefined
}

function extractStderr(error: unknown): string {
  if (error && typeof error === 'object' && 'stderr' in error) {
    const stderr = (error as { stderr?: unknown }).stderr
    if (typeof stderr === 'string' && stderr.trim()) {
      return stderr.trim()
    }
  }
  return error instanceof Error ? error.message : String(error)
}

function runSudoWithPassword(
  sudoBin: string,
  command: string,
  args: string[],
  password: string
): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    const proc = spawn(sudoBin, ['-S', '-p', '', '--', command, ...args], {
      stdio: ['pipe', 'ignore', 'pipe']
    })

    let stderr = ''
    let settled = false
    const finish = (err?: Error): void => {
      if (settled) return
      settled = true
      clearTimeout(timer)
      if (err) reject(err)
      else resolve()
    }

    const timer = setTimeout(() => {
      proc.kill('SIGKILL')
      finish(new Error(`sudo timed out after ${SUDO_TIMEOUT_MS}ms`))
    }, SUDO_TIMEOUT_MS)

    proc.stdin.on('error', () => {})
    proc.stderr.on('data', (chunk: Buffer | string) => {
      stderr += chunk.toString()
    })

    proc.once('error', (err) => finish(err))

    proc.once('close', (code) => {
      if (code === 0) {
        finish()
        return
      }
      finish(new Error(stderr.trim() || `sudo exited with code ${code ?? 'unknown'}`))
    })

    proc.stdin.write(`${password}\n`)
    proc.stdin.end()
  })
}

export async function runElevatedLinuxCommand(command: string, args: string[]): Promise<void> {
  const pkexecBin = resolveSystemBinary('pkexec')
  try {
    await execFilePromise(pkexecBin, [command, ...args], { timeout: PKEXEC_TIMEOUT_MS })
    return
  } catch (error) {
    const code = extractExitCode(error)
    if (code === 126) {
      throw new ElevationCancelledError()
    }
    if (code !== 'ENOENT' && code !== 127) {
      throw new Error(extractStderr(error))
    }
  }

  const sudoBin = resolveSystemBinary('sudo')
  let nonInteractiveError: unknown
  try {
    await execFilePromise(sudoBin, ['-n', '--', command, ...args], { timeout: 30000 })
    return
  } catch (error) {
    if (extractExitCode(error) === 'ENOENT') {
      throw new Error('Neither pkexec nor sudo is available for privilege elevation')
    }
    nonInteractiveError = error
  }

  // If `sudo -n true` succeeds, credentials are already cached and `command` itself failed.
  const credentialsCached = await execFilePromise(sudoBin, ['-n', 'true'], { timeout: 5000 })
    .then(() => true)
    .catch(() => false)
  if (credentialsCached) {
    throw new Error(extractStderr(nonInteractiveError))
  }

  const prompt = customPromptHandler ?? defaultSudoPasswordPrompt
  const displayCommand = [command, ...args].join(' ')
  const password = await prompt({ requestId: randomUUID(), command: displayCommand })
  if (password === null) {
    throw new ElevationCancelledError()
  }

  await runSudoWithPassword(sudoBin, command, args, password)
}

export function parseGetcapCapabilities(output: string): Set<string> {
  const caps = new Set<string>()
  const trimmed = output.trim()
  if (!trimmed) return caps

  // Supports both `libcap < 2.41` (`/path/to/bin = cap_a,cap_b+ep`)
  // and `libcap >= 2.41` (`/path/to/bin cap_a,cap_b=ep`).
  const eqSplit = trimmed.lastIndexOf(' = ')
  let specPart = ''
  if (eqSplit >= 0) {
    specPart = trimmed.slice(eqSplit + 3).trim()
  } else {
    const match = trimmed.match(/\s+(cap_[a-z0-9_,+=\s-]+)$/i)
    if (match) {
      specPart = match[1].trim()
    }
  }
  if (!specPart) return caps

  for (const clause of specPart.split(/\s+/)) {
    const match = clause.match(/^([a-z0-9_,]+)[+=]([a-z]+)$/i)
    if (!match) continue
    const flags = match[2].toLowerCase()
    if (!flags.includes('e') || !flags.includes('p')) continue
    for (const name of match[1].toLowerCase().split(',')) {
      if (name) caps.add(name)
    }
  }
  return caps
}

export async function hasCoreCapabilities(corePath: string): Promise<boolean> {
  try {
    const getcapBin = resolveSystemBinary('getcap')
    const { stdout } = await execFilePromise(getcapBin, [corePath], { timeout: 5000 })
    const granted = parseGetcapCapabilities(stdout)
    return REQUIRED_LINUX_CAPS.every((cap) => granted.has(cap))
  } catch {
    return false
  }
}

export async function grantCoreCapabilities(corePath: string): Promise<void> {
  const setcapBin = resolveSystemBinary('setcap')
  await runElevatedLinuxCommand(setcapBin, [SETCAP_SPEC, corePath])
}

export async function revokeCoreCapabilities(corePath: string): Promise<void> {
  if (!(await hasCoreCapabilities(corePath))) return
  const setcapBin = resolveSystemBinary('setcap')
  await runElevatedLinuxCommand(setcapBin, ['-r', corePath])
}

function unescapeMountInfoPath(raw: string): string {
  return raw.replace(/\\([0-7]{3})/g, (_m, oct: string) => String.fromCharCode(parseInt(oct, 8)))
}

export function isMountPointNosuid(targetRealPath: string, mountInfoContent: string): boolean {
  let bestMountPoint = ''
  let bestOptions: string[] = []

  for (const line of mountInfoContent.split('\n')) {
    if (!line.trim()) continue
    const fields = line.split(' ')
    if (fields.length < 6) continue
    const mountPoint = unescapeMountInfoPath(fields[4])
    const matches =
      mountPoint === '/' ||
      targetRealPath === mountPoint ||
      targetRealPath.startsWith(mountPoint + '/')
    if (matches && mountPoint.length >= bestMountPoint.length) {
      bestMountPoint = mountPoint
      bestOptions = fields[5].split(',')
    }
  }

  return bestOptions.includes('nosuid')
}

export async function isPathOnNosuidMount(targetPath: string): Promise<boolean> {
  try {
    const candidate = existsSync(targetPath) ? targetPath : path.dirname(targetPath)
    const [realTarget, mountInfo] = await Promise.all([
      realpath(candidate),
      readFile('/proc/self/mountinfo', 'utf-8')
    ])
    return isMountPointNosuid(realTarget, mountInfo)
  } catch {
    return false
  }
}

export async function isRootOwnedSecureBinary(targetPath: string): Promise<boolean> {
  try {
    const normalized = path.resolve(targetPath)
    const fileStat = await lstat(normalized)
    if (!fileStat.isFile() || fileStat.isSymbolicLink()) return false
    if (fileStat.uid !== 0) return false
    if ((fileStat.mode & 0o6022) !== 0 || (fileStat.mode & 0o111) === 0) return false

    let current = path.dirname(normalized)
    while (true) {
      const dirStat = await lstat(current)
      if (!dirStat.isDirectory() || dirStat.isSymbolicLink()) return false
      if (dirStat.uid !== 0 || (dirStat.mode & 0o022) !== 0) return false
      const parent = path.dirname(current)
      if (parent === current) break
      current = parent
    }
    return true
  } catch {
    return false
  }
}

async function sha256ForStat(
  filePath: string,
  fileStat: { dev?: number; ino?: number; size?: number; mtimeMs?: number }
): Promise<string> {
  const hasStatIdentity =
    typeof fileStat.ino === 'number' &&
    typeof fileStat.size === 'number' &&
    typeof fileStat.mtimeMs === 'number'
  const sig = `${fileStat.dev ?? 0}:${fileStat.ino ?? 0}:${fileStat.size ?? 0}:${fileStat.mtimeMs ?? 0}`
  if (hasStatIdentity) {
    const cached = sha256StatCache.get(filePath)
    if (cached && cached.sig === sig) {
      return cached.sha256
    }
  }
  const content = await readFile(filePath)
  const sha256 = createHash('sha256').update(content).digest('hex')
  if (hasStatIdentity) {
    if (sha256StatCache.size >= 8) {
      sha256StatCache.clear()
    }
    sha256StatCache.set(filePath, { sig, sha256 })
  }
  return sha256
}

export async function isSpecificCoreBlessed(
  userCorePath: string,
  blessedPath = BLESSED_SPECIFIC_CORE_PATH
): Promise<boolean> {
  try {
    if (!(await isRootOwnedSecureBinary(blessedPath))) {
      return false
    }
    const [userStat, blessedStat] = await Promise.all([lstat(userCorePath), lstat(blessedPath)])
    if (
      !userStat.isFile() ||
      userStat.isSymbolicLink() ||
      !blessedStat.isFile() ||
      blessedStat.isSymbolicLink()
    ) {
      return false
    }
    if (
      typeof userStat.size === 'number' &&
      typeof blessedStat.size === 'number' &&
      (userStat.size <= 0 || userStat.size !== blessedStat.size)
    ) {
      return false
    }
    const [userHash, blessedHash] = await Promise.all([
      sha256ForStat(userCorePath, userStat),
      sha256ForStat(blessedPath, blessedStat)
    ])
    return userHash === blessedHash
  } catch {
    return false
  }
}
