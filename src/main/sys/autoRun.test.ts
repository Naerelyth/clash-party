import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'

const EXE = 'C:\\Program Files\\Clash Party\\Clash Party.exe'
const OLD_EXE = 'D:\\Old\\Clash Party.exe'

const mocks = vi.hoisted(() => ({
  exec: vi.fn(),
  execFile: vi.fn(),
  existsSync: vi.fn(),
  rm: vi.fn(),
  writeFile: vi.fn(),
  checkAdminPrivileges: vi.fn(),
  exePath: ''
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
  exePath: () => mocks.exePath,
  homeDir: 'C:\\Users\\me'
}))
vi.mock('../utils/logger', () => ({
  managerLogger: { info: vi.fn(), debug: vi.fn(), warn: vi.fn(), error: vi.fn() }
}))
vi.mock('../core/admin', () => ({ checkAdminPrivileges: mocks.checkAdminPrivileges }))

const CURRENT_TASK = `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Actions Context="Author">
    <Exec>
      <Command>"C:\\Program Files\\Clash Party\\Clash Party.exe"</Command>
    </Exec>
  </Actions>
</Task>`

type ExecCallback = (error: Error | null, result?: { stdout: string; stderr: string }) => void

// `task` is the scheduled task XML, or null when the task does not exist.
// `registry` is the program in the Run key entry, or false when there is no entry.
function mockWindows(
  task: string | null,
  registry: string | false = false,
  declineUac = false
): void {
  mocks.exec.mockImplementation((command: string, ...rest: unknown[]) => {
    const cb = rest[rest.length - 1] as ExecCallback
    if (command.includes('/query')) {
      if (task === null) cb(new Error('ERROR: The system cannot find the file specified.'))
      else cb(null, { stdout: `Active code page: 437\r\n${task}`, stderr: '' })
    } else {
      // The non-admin path asks for UAC; declining makes PowerShell fail.
      if (command.includes('RunAs') && declineUac)
        cb(new Error('The operation was canceled by the user.'))
      else cb(null, { stdout: '', stderr: '' })
    }
  })
  mocks.execFile.mockImplementation((_file: string, args: string[], cb: ExecCallback) => {
    if (args[0] === 'query' && !registry) cb(new Error('not found'))
    else
      cb(null, {
        stdout: registry ? `\r\n    clash-party    REG_SZ    "${registry}"\r\n\r\n` : '',
        stderr: ''
      })
  })
}

const originalPlatform = process.platform

beforeEach(() => {
  vi.resetModules()
  for (const mock of Object.values(mocks)) if (typeof mock === 'function') mock.mockReset()
  mocks.exePath = EXE
  mocks.rm.mockResolvedValue(undefined)
  mocks.writeFile.mockResolvedValue(undefined)
  Object.defineProperty(process, 'platform', { value: 'win32' })
})

afterEach(() => {
  Object.defineProperty(process, 'platform', { value: originalPlatform })
})

describe('checkAutoRun on Windows', () => {
  it('reports the current logon task as enabled', async () => {
    mockWindows(CURRENT_TASK)
    const { checkAutoRun } = await import('./autoRun')
    expect(await checkAutoRun()).toBe(true)
  })

  it('recognises the current task when schtasks prints UTF-16', async () => {
    mockWindows(CURRENT_TASK.split('').join('\0'))
    const { checkAutoRun } = await import('./autoRun')
    expect(await checkAutoRun()).toBe(true)
  })

  it('falls back to the registry entry when no task exists', async () => {
    mockWindows(null, EXE)
    const { checkAutoRun } = await import('./autoRun')
    expect(await checkAutoRun()).toBe(true)
  })

  it('does not count a task that starts a copy in another folder (#1644)', async () => {
    mockWindows(CURRENT_TASK.replace(EXE, OLD_EXE))
    const { checkAutoRun } = await import('./autoRun')
    expect(await checkAutoRun()).toBe(false)
  })

  it('does not count a registry entry that starts a copy in another folder (#1644)', async () => {
    mockWindows(null, OLD_EXE)
    const { checkAutoRun } = await import('./autoRun')
    expect(await checkAutoRun()).toBe(false)
  })

  it('recognises the current program when the code page garbles its path', async () => {
    mocks.exePath = 'D:\\软件\\Clash Party\\Clash Party.exe'
    mockWindows(CURRENT_TASK.replace(EXE, 'D:\\??\\Clash Party\\Clash Party.exe'))
    const { checkAutoRun } = await import('./autoRun')
    expect(await checkAutoRun()).toBe(true)

    mockWindows(null, 'D:\\\ufffd\ufffd\ufffd\\Clash Party\\Clash Party.exe')
    expect(await checkAutoRun()).toBe(true)
  })

  it('reports disabled when there is no task and no registry entry', async () => {
    mockWindows(null)
    const { checkAutoRun } = await import('./autoRun')
    expect(await checkAutoRun()).toBe(false)
  })
})

describe('enableAutoRun on Windows', () => {
  it('falls back to the registry when UAC is declined and no task exists', async () => {
    mockWindows(null, false, true)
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

  it.each([OLD_EXE, 'D:\\??\\Clash Party.exe'])(
    'does not start two copies when UAC is declined and the task starts %s',
    async (program) => {
      mockWindows(CURRENT_TASK.replace(EXE, program), false, true)
      mocks.existsSync.mockImplementation((file: string) => file === OLD_EXE)
      mocks.checkAdminPrivileges.mockResolvedValue(false)
      const { enableAutoRun } = await import('./autoRun')

      await expect(enableAutoRun()).rejects.toThrow()
      expect(mocks.execFile.mock.calls.some((call) => call[1][0] === 'add')).toBe(false)
    }
  )

  it('falls back to the registry when UAC is declined and the other copy is gone', async () => {
    mockWindows(CURRENT_TASK.replace(EXE, OLD_EXE), false, true)
    mocks.existsSync.mockReturnValue(false)
    mocks.checkAdminPrivileges.mockResolvedValue(false)
    const { enableAutoRun } = await import('./autoRun')

    await enableAutoRun()
    const regAdd = mocks.execFile.mock.calls.find((call) => call[1][0] === 'add')
    expect(regAdd?.[1]).toContain(`"${EXE}"`)
  })

  it('does not add the registry entry when the task was rewritten', async () => {
    mockWindows(CURRENT_TASK, false, true)
    mocks.checkAdminPrivileges.mockResolvedValue(false)
    const { enableAutoRun } = await import('./autoRun')

    await enableAutoRun()
    expect(mocks.execFile.mock.calls.some((call) => call[1][0] === 'add')).toBe(false)
  })
})
