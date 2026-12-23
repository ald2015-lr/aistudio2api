import { onScopeDispose, ref, watch, type Ref } from 'vue'

// 服务端时钟（移植自上游 c77dd89 的 elapsed.ts）：状态接口的 time 为生成这份状态的服务端时刻，管理页据此估计服务端时钟与本机时钟之差，
// 把服务端给出的时刻（启动、停止步骤的 transition_since 等）换算成本机时刻再算已用时间，不受浏览器时钟偏差影响。
// 约束：差值取最近 OFFSET_SAMPLES 份状态中最大的一个：状态在途中耽搁只会让差值偏小；只取最近几份，本机时钟被校准后差值随之更新

// OFFSET_SAMPLES 为参与估计的最近状态份数（状态每 3 秒轮询一次，另有推送，约覆盖最近半分钟）
const OFFSET_SAMPLES = 10

// ServerClock 为一台服务器的时钟差：sync 记一个样本（服务端时刻的毫秒数，不是数时不变），offset 为服务端减本机（没有样本时为 0）
interface ServerClock {
  sync: (server: number) => void
  offset: () => number
  reset: () => void
}

function newClock(): ServerClock {
  const offsets: number[] = []
  return {
    sync: (server) => {
      if (Number.isNaN(server)) return
      offsets.push(server - Date.now())
      if (offsets.length > OFFSET_SAMPLES) offsets.splice(0, offsets.length - OFFSET_SAMPLES)
    },
    offset: () => (offsets.length === 0 ? 0 : Math.max(...offsets)),
    reset: () => {
      offsets.length = 0
    },
  }
}

// viewed 为正在查看的服务器（平时就是本机，主控的管理页上可以是一台节点）的时钟，下面的函数都用它；controllerClock 总是主控自己的
// （多服务器接口每次回答的 Date 响应头，见 cluster.ts）：装机进度的时刻是主控的，查看节点时也要按主控的时钟算
const viewed = newClock()
export const controllerClock: ServerClock = newClock()

// syncServerClock 以一份状态的服务端时刻 time 校准时钟差；旧版服务端没有 time 时不变（没有样本时按本机时钟）
export function syncServerClock(time: string | undefined): void {
  if (time !== undefined) viewed.sync(Date.parse(time))
}

// resetServerClock 在换了要查看的服务器时去掉原来那台的样本：取的是最近几份里最大的，留着的话要等新的样本把它们全部挤掉才对
export function resetServerClock(): void {
  viewed.reset()
}

// serverTime 把服务端时刻换算成本机时钟的毫秒时刻
export function serverTime(time: string): number {
  return Date.parse(time) - viewed.offset()
}

// serverNow 返回按时钟差换算的服务端当前毫秒时刻（没有样本时按本机时钟）：按服务端时间筛选的条件（如“最近 N 小时”）用它
export function serverNow(): number {
  return Date.now() + viewed.offset()
}

// elapsedSecondsSince 返回从服务端时刻 since 到本机时刻 now 的已用整秒数，since 晚于 now（时钟差估计偏小）时为 0；clock 为 since 是
// 哪台服务器的时刻（默认正在查看的）
export function elapsedSecondsSince(since: string, now: number, clock = viewed): number {
  const start = Date.parse(since) - clock.offset()
  return Number.isNaN(start) ? 0 : Math.floor(Math.max(0, now - start) / 1000)
}

// useSecondClock 返回 active 为真期间每秒刷新的本机毫秒时刻，active 变化时立即刷新一次
export function useSecondClock(active: () => boolean): Readonly<Ref<number>> {
  return useSyncedSecondClock(active).now
}

// useSyncedSecondClock 与 useSecondClock 相同，另给 sync()：把时刻刷新到现在，并从现在起重新每秒跳动。
// 倒计时在 active 已为真时换了起点（例如已在倒数验证码时又取出明文）要调用它：否则 now 最多落后 1 秒，倒计时会多出 1 秒
export function useSyncedSecondClock(active: () => boolean): {
  now: Readonly<Ref<number>>
  sync: () => void
} {
  const now = ref(Date.now())
  let timer: number | undefined
  let running = false
  const sync = (): void => {
    window.clearInterval(timer)
    now.value = Date.now()
    timer = running ? window.setInterval(() => (now.value = Date.now()), 1000) : undefined
  }
  watch(
    active,
    (value) => {
      running = value
      sync()
    },
    { immediate: true },
  )
  onScopeDispose(() => window.clearInterval(timer))
  return { now, sync }
}
