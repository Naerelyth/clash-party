import { Button, Card, CardBody, CardFooter } from '@heroui/react'
import { FaCircleArrowDown, FaCircleArrowUp } from 'react-icons/fa6'
import { useLocation } from 'react-router-dom'
import { calcTraffic } from '@renderer/utils/calc'
import { layoutTrayTraffic, type TrayTrafficLayout } from '@renderer/utils/tray-traffic-layout'
import React, { useEffect, useState, useMemo, useRef, useCallback } from 'react'
import { useSortable } from '@dnd-kit/sortable'
import { CSS } from '@dnd-kit/utilities'
import { IoLink } from 'react-icons/io5'
import { useAppConfig } from '@renderer/hooks/use-app-config'
import { useControledMihomoConfig } from '@renderer/hooks/use-controled-mihomo-config'
import { platform } from '@renderer/utils/init'
import { getTrayTrafficStyle, updateTrayIcon } from '@renderer/utils/ipc'
import { Line } from 'react-chartjs-2'
import {
  Chart as ChartJS,
  CategoryScale,
  LinearScale,
  PointElement,
  LineElement,
  Filler,
  ChartOptions,
  ScriptableContext
} from 'chart.js'
import { useTranslation } from 'react-i18next'
import SiderItem from './sider-item'

// 注册 Chart.js 组件
ChartJS.register(CategoryScale, LinearScale, PointElement, LineElement, Filler)

interface Props {
  iconOnly?: boolean
  expanded?: boolean
}
const ConnCard: React.FC<Props> = (props) => {
  const { iconOnly, expanded } = props
  const { appConfig } = useAppConfig()
  const { controledMihomoConfig } = useControledMihomoConfig()
  const {
    showTraffic = false,
    connectionCardStatus = 'col-span-2',
    disableAnimations = false,
    hideConnectionCardWave = false,
    disableTrayIconColor = false,
    trayTrafficFontSize = 'small',
    trayTrafficTextColor = 'auto'
  } = appConfig || {}
  const sysProxyEnabled = appConfig?.sysProxy?.enable
  const tunEnabled = controledMihomoConfig?.tun?.enable
  const location = useLocation()
  const match = location.pathname.includes('/connections')
  const { t } = useTranslation()

  const [upload, setUpload] = useState(0)
  const [download, setDownload] = useState(0)
  const {
    attributes,
    listeners,
    setNodeRef,
    transform: tf,
    transition,
    isDragging
  } = useSortable({
    id: 'connection'
  })
  const [series, setSeries] = useState(Array(10).fill(0))

  // 使用 useRef 替代模块级变量
  const currentUploadRef = useRef<number | undefined>(undefined)
  const currentDownloadRef = useRef<number | undefined>(undefined)
  const hasShowTrafficRef = useRef(false)
  const showTrafficRef = useRef(showTraffic)
  showTrafficRef.current = showTraffic

  // Chart.js 配置
  const chartData = useMemo(() => {
    return {
      labels: Array(10).fill(''),
      datasets: [
        {
          data: series,
          fill: true,
          backgroundColor: (context: ScriptableContext<'line'>) => {
            const chart = context.chart
            const { ctx, chartArea } = chart
            if (!chartArea) {
              return 'transparent'
            }

            const gradient = ctx.createLinearGradient(0, chartArea.top, 0, chartArea.bottom)

            // 颜色处理
            const isMatch = location.pathname.includes('/connections')
            const baseColor = isMatch ? '6, 182, 212' : '161, 161, 170' // primary vs foreground 的近似 RGB 值

            gradient.addColorStop(0, `rgba(${baseColor}, 0.8)`)
            gradient.addColorStop(1, `rgba(${baseColor}, 0)`)
            return gradient
          },
          borderColor: 'transparent',
          pointRadius: 0,
          pointHoverRadius: 0,
          tension: 0.4
        }
      ]
    }
  }, [series, location.pathname])

  const chartOptions: ChartOptions<'line'> = {
    responsive: true,
    maintainAspectRatio: false,
    plugins: {
      legend: {
        display: false
      }
    },
    scales: {
      x: {
        display: false
      },
      y: {
        display: false
      }
    },
    elements: {
      line: {
        borderWidth: 0
      }
    },
    interaction: {
      intersect: false
    },
    animation: {
      duration: 0
    }
  }

  const transform = tf ? { x: tf.x, y: tf.y, scaleX: 1, scaleY: 1 } : null

  // 使用 useCallback 创建稳定的 handler 引用，通过 ref 读取 showTraffic 避免重建
  const handleTraffic = useCallback((_e: unknown, ...args: unknown[]) => {
    const info = args[0] as IMihomoTrafficInfo
    setUpload(info.up)
    setDownload(info.down)
    setSeries((prev) => {
      const data = [...prev]
      data.shift()
      data.push(info.up + info.down)
      return data
    })
    if (platform === 'darwin' && showTrafficRef.current) {
      const up = info.up
      const down = info.down
      if (up !== currentUploadRef.current || down !== currentDownloadRef.current) {
        currentUploadRef.current = up
        currentDownloadRef.current = down
        const png = renderTrafficIcon(up, down)
        window.electron.ipcRenderer.send('trayIconUpdate', png, true, trayIconColored)
      }
    }
  }, [])

  useEffect(() => {
    return window.electron.ipcRenderer.on('mihomoTraffic', handleTraffic)
  }, [handleTraffic])

  // showTraffic 开关切换时统一管理托盘图标
  useEffect(() => {
    if (platform !== 'darwin') return
    if (showTraffic) {
      // 开启：立即显示默认流量图标，重置缓存以确保下次流量事件触发更新
      currentUploadRef.current = undefined
      currentDownloadRef.current = undefined
      const png = renderTrafficIcon(0, 0)
      window.electron.ipcRenderer.send('trayIconUpdate', png, true, trayIconColored)
      hasShowTrafficRef.current = true
    } else if (hasShowTrafficRef.current) {
      // 关闭：先让主进程退出流量图标模式（enabled=false 会清掉它的提前 return），
      // 再请主进程用 resources 里的真实图标重绘一次；只发这条 IPC 的话托盘会一直停在
      // 渲染进程发过去的这张兜底图上，状态色丢失且必须重启才恢复
      window.electron.ipcRenderer.send('trayIconUpdate', trayIconBase64, false, false)
      hasShowTrafficRef.current = false
      updateTrayIcon().catch(() => {})
    }
  }, [showTraffic])

  // "Auto" text color follows the system appearance, so redraw when it changes (#2196)
  const [menuBarAppearance, setMenuBarAppearance] = useState(0)
  useEffect(() => {
    if (platform !== 'darwin') return
    return window.electron.ipcRenderer.on('menuBarAppearanceChanged', () =>
      setMenuBarAppearance((n) => n + 1)
    )
  }, [])

  // 网速图标是渲染进程把图标和文字合成一张图交给主进程显示的，主进程无法再往上叠状态色，
  // 所以系统代理/虚拟网卡的颜色必须在这里一起画进去，否则打开网速显示后颜色就失效（#1143）。
  useEffect(() => {
    if (platform !== 'darwin' || !showTraffic) return
    let cancelled = false
    const syncTrayStyle = async (): Promise<void> => {
      const style = await getTrayTrafficStyle()
      let logo: HTMLImageElement | null = null
      if (style.icon) {
        const image = new Image()
        image.src = style.icon
        // 先解码再启用，避免这一帧画出一个没有图标的托盘
        try {
          await image.decode()
          logo = image
        } catch {
          logo = null
        }
      }
      if (cancelled) return
      trayLogo = logo
      trayTextColor = style.textColor
      trayFontSize = trayTrafficFontSizes[trayTrafficFontSize] ?? trayTrafficFontSizes.small
      trayIconColored = style.colored
      const png = renderTrafficIcon(currentUploadRef.current ?? 0, currentDownloadRef.current ?? 0)
      window.electron.ipcRenderer.send('trayIconUpdate', png, true, style.colored)
    }
    syncTrayStyle().catch(() => {})
    return (): void => {
      cancelled = true
    }
  }, [
    showTraffic,
    sysProxyEnabled,
    tunEnabled,
    disableTrayIconColor,
    trayTrafficTextColor,
    trayTrafficFontSize,
    menuBarAppearance
  ])

  if (iconOnly) {
    return (
      <SiderItem
        className={connectionCardStatus}
        title={t('sider.cards.connections')}
        route="/connections"
        icon={<IoLink className="text-[20px]" />}
        expanded={expanded}
      />
    )
  }

  return (
    <div
      style={{
        position: 'relative',
        transform: CSS.Transform.toString(transform),
        transition,
        zIndex: isDragging ? 'calc(infinity)' : undefined
      }}
      className={`${connectionCardStatus} conn-card`}
    >
      {connectionCardStatus === 'col-span-2' ? (
        <>
          <Card
            fullWidth
            ref={setNodeRef}
            {...attributes}
            {...listeners}
            className={`${match ? 'bg-primary' : 'hover:bg-primary/30'} ${disableAnimations ? '' : `motion-reduce:transition-transform-background ${isDragging ? 'scale-[0.95] tap-highlight-transparent' : ''}`}`}
          >
            {!hideConnectionCardWave && (
              <div className="w-full h-full absolute top-0 left-0 pointer-events-none overflow-hidden rounded-[14px]">
                <Line data={chartData} options={chartOptions} />
              </div>
            )}
            <CardBody className="pb-1 pt-0 px-0">
              <div className="flex justify-between">
                <Button
                  isIconOnly
                  className="bg-transparent pointer-events-none"
                  variant="flat"
                  color="default"
                >
                  <IoLink
                    color="default"
                    className={`${match ? 'text-primary-foreground' : 'text-foreground'} text-[24px]`}
                  />
                </Button>
                <div
                  className={`p-2 w-full ${match ? 'text-primary-foreground' : 'text-foreground'} `}
                >
                  <div className="flex justify-between">
                    <div className="w-full text-right mr-2">{calcTraffic(upload)}/s</div>
                    <FaCircleArrowUp className="h-[24px] leading-[24px]" />
                  </div>
                  <div className="flex justify-between">
                    <div className="w-full text-right mr-2">{calcTraffic(download)}/s</div>
                    <FaCircleArrowDown className="h-[24px] leading-[24px]" />
                  </div>
                </div>
              </div>
            </CardBody>
            <CardFooter className="pt-1">
              <h3
                className={`text-md font-bold sider-card-title ${match ? 'text-primary-foreground' : 'text-foreground'}`}
              >
                {t('sider.cards.connections')}
              </h3>
            </CardFooter>
          </Card>
        </>
      ) : (
        <Card
          fullWidth
          ref={setNodeRef}
          {...attributes}
          {...listeners}
          className={`${match ? 'bg-primary' : 'hover:bg-primary/30'} ${disableAnimations ? '' : `motion-reduce:transition-transform-background ${isDragging ? 'scale-[0.95] tap-highlight-transparent' : ''}`}`}
        >
          <CardBody className="pb-1 pt-0 px-0">
            <div className="flex justify-between">
              <Button
                isIconOnly
                className="bg-transparent pointer-events-none"
                variant="flat"
                color="default"
              >
                <IoLink
                  color="default"
                  className={`${match ? 'text-primary-foreground' : 'text-foreground'} text-[24px] font-bold`}
                />
              </Button>
            </div>
          </CardBody>
          <CardFooter className="pt-1">
            <h3
              className={`text-md font-bold ${match ? 'text-primary-foreground' : 'text-foreground'}`}
            >
              {t('sider.cards.connections')}
            </h3>
          </CardFooter>
        </Card>
      )}
    </div>
  )
}

export default ConnCard

const trayIconBase64 = `data:image/png;base64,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`

// 最小宽度和高度；实际宽度按字号固定（见 layoutTrayTraffic），同步渲染避免闪烁
const ICON_W = 156
const ICON_H = 36
let trafficCanvas: HTMLCanvasElement | null = null
let trafficCtx: CanvasRenderingContext2D | null = null
const trafficIcon = new Image()
let trafficIconLoaded = false
trafficIcon.onload = () => {
  trafficIconLoaded = true
}
trafficIcon.src = trayIconBase64

// 主进程下发的托盘样式（见 getTrayTrafficStyle）。拿不到时退回内置图标和黑色文字，
// 也就是原来的 template image 行为。
let trayLogo: HTMLImageElement | null = null
// PingFang SC 的“/”在一行中线上下各伸出约 0.46em，数字和字母约 0.37em，再加上抗锯齿。
// 两行字放进 36px 高的画布，最大只能到 20px 左右：再大就要么“/”被上下边缘切掉，
// 要么往里挪之后两行字贴在一起。
const trayTrafficFontSizes = { small: 18, medium: 19, large: 20 }
let trayFontSize = trayTrafficFontSizes.small
let trayTextColor = 'black'
let trayIconColored = false
// 每个字号只量一次，见 layoutTrayTraffic
const trayTrafficLayouts = new Map<number, TrayTrafficLayout>()

function renderTrafficIcon(upload: number, download: number): string {
  if (!trafficCanvas) {
    trafficCanvas = document.createElement('canvas')
    trafficCanvas.width = ICON_W
    trafficCanvas.height = ICON_H
    trafficCtx = trafficCanvas.getContext('2d')
  }
  if (!trafficCtx) {
    return trayIconBase64
  }
  const ctx = trafficCtx
  const font = `bold ${trayFontSize}px "PingFang SC"`
  let layout = trayTrafficLayouts.get(trayFontSize)
  if (!layout) {
    ctx.font = font
    ctx.textBaseline = 'middle'
    layout = layoutTrayTraffic(
      (text) => {
        const metrics = ctx.measureText(text)
        return {
          width: metrics.width,
          ascent: metrics.actualBoundingBoxAscent,
          descent: metrics.actualBoundingBoxDescent
        }
      },
      ICON_W,
      ICON_H
    )
    trayTrafficLayouts.set(trayFontSize, layout)
  }
  // 改画布宽度会重置 context 的状态，字体等设置要放在这之后
  if (trafficCanvas.width !== layout.width) trafficCanvas.width = layout.width
  ctx.clearRect(0, 0, layout.width, ICON_H)
  const logo = trayLogo ?? (trafficIconLoaded ? trafficIcon : null)
  if (logo) {
    ctx.drawImage(logo, 0, 0, ICON_H, ICON_H)
  }
  ctx.font = font
  ctx.fillStyle = trayTextColor
  ctx.textAlign = 'right'
  ctx.textBaseline = 'middle'
  // 少见的“1000.0 XB/s”比预留宽度宽一位，由 maxWidth 压进文字区，不撑宽画布也不压到图标
  ctx.fillText(`${calcTraffic(upload)}/s`, layout.width, layout.upperY, layout.textWidth)
  ctx.fillText(`${calcTraffic(download)}/s`, layout.width, layout.lowerY, layout.textWidth)
  return trafficCanvas.toDataURL('image/png')
}
