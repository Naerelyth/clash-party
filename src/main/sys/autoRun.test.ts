import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'

const mocks = vi.hoisted(() => ({
  exec: vi.fn(),
  execFile: vi.fn(),
  existsSync: vi.fn(),
  rm: vi.fn(),
  writeFile: vi.fn(),
  checkAdminPrivileges: vi.fn()
}))

vi.mock('child_process', () => ({ exec: mocks.exec, execFile: mocks.execFile }))
vi.mock('fs', () => ({ existsSync: mocks.existsSync }))
vi.mock('fs/promises', () => ({
  mkdir: vi.fn(),
  readFile: vi.fn(),
  rm: mocks.rm,
  writeFile: mocks.writeFile
}))
vi.mock('electron', () => ({ app: {} }))
vi.mock('../utils/dirs', () => ({
  exePath: () => 'C:\\Program Files\\Clash Party\\Clash Party.exe',
  homeDir: 'C:\\Users\\me'
}))
vi.mock('../utils/logger', () => ({
  managerLogger: { info: vi.fn(), debug: vi.fn(), warn: vi.fn(), error: vi.fn() }
}))
vi.mock('../core/admin', () => ({ checkAdminPrivileges: mocks.checkAdminPrivileges }))

type ExecCallback = (error: Error | null, result?: { stdout: string; stderr: string }) => void

function mockWindows(hasTask: boolean, registry = false, declineUac = false): void {
  mocks.exec.mockImplementation((command: string, ...rest: unknown[]) => {
    const cb = rest[rest.length - 1] as ExecCallback
    if (command.includes('/query')) {
      if (!hasTask) cb(new Error('ERROR: The system cannot find the file specified.'))
      else cb(null, { stdout: '', stderr: '' })
    } else {
      // The non-admin path asks for UAC; declining makes PowerShell fail.
      if (command.includes('RunAs') && declineUac)
        cb(new Error('The operation was canceled by the user.'))
      else cb(null, { stdout: '', stderr: '' })
    }
  })
  mocks.execFile.mockImplementation((_file: string, args: string[], cb: ExecCallback) => {
    if (args[0] === 'query' && !registry) cb(new Error('not found'))
    else cb(null, { stdout: registry ? 'clash-party    REG_SZ    "x"' : '', stderr: '' })
  })
}

const originalPlatform = process.platform

beforeEach(() => {
  vi.resetModules()
  for (const mock of Object.values(mocks)) if (typeof mock === 'function') mock.mockReset()
  mocks.rm.mockResolvedValue(undefined)
  mocks.writeFile.mockResolvedValue(undefined)
  Object.defineProperty(process, 'platform', { value: 'win32' })
})

afterEach(() => {
  Object.defineProperty(process, 'platform', { value: originalPlatform })
})

describe('checkAutoRun on Windows', () => {
  it('reports the logon task as enabled', async () => {
    mockWindows(true)
    const { checkAutoRun } = await import('./autoRun')
    expect(await checkAutoRun()).toBe(true)
  })

  it('falls back to the registry entry when no task exists', async () => {
    mockWindows(false, true)
    const { checkAutoRun } = await import('./autoRun')
    expect(await checkAutoRun()).toBe(true)
  })

  it('reports disabled when there is no task and no registry entry', async () => {
    mockWindows(false)
    const { checkAutoRun } = await import('./autoRun')
    expect(await checkAutoRun()).toBe(false)
  })
})

describe('enableAutoRun on Windows', () => {
  it('falls back to the registry when UAC is declined and no task exists', async () => {
    mockWindows(false, false, true)
    mocks.checkAdminPrivileges.mockResolvedValue(false)
    const { enableAutoRun } = await import('./autoRun')

    await enableAutoRun()
    const regAdd = mocks.execFile.mock.calls.find((call) => call[1][0] === 'add')
    expect(regAdd?.[1]).toEqual(
      expect.arrayContaining([
        '/v',
        'clash-party',
        '/d',
        '"C:\\Program Files\\Clash Party\\Clash Party.exe"'
      ])
    )
  })

  it('does not add the registry entry when the task exists', async () => {
    mockWindows(true, false, true)
    mocks.checkAdminPrivileges.mockResolvedValue(false)
    const { enableAutoRun } = await import('./autoRun')

    await enableAutoRun()
    expect(mocks.execFile.mock.calls.some((call) => call[1][0] === 'add')).toBe(false)
  })
})
