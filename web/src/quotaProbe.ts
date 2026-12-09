// 额度试探（冷启动学习期，QUOTA_PROBE_LIMIT，见 app/quota_probe.go）在服务配置页的取值规则，与服务端校验一致

// quotaProbeLimitMax 为 QUOTA_PROBE_LIMIT 的上限（每个号池每个模型同时最多几个冷启动试探）
export const quotaProbeLimitMax = 4

// quotaProbeLimitValid 判断额度试探并发数可以保存：0（关闭）到 quotaProbeLimitMax 的整数；旧版服务端不返回这一项时（undefined）不校验
export function quotaProbeLimitValid(value: unknown): boolean {
  if (value === undefined) return true
  return (
    typeof value === 'number' &&
    Number.isInteger(value) &&
    value >= 0 &&
    value <= quotaProbeLimitMax
  )
}
