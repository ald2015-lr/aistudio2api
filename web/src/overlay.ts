import type { Directive } from 'vue'

// OverlayPress 为一个遮罩的关闭函数，以及最近一次按下、松开是否直接落在遮罩本身（不在对话框里）
interface OverlayPress {
  close: () => void
  pressed: boolean
  released: boolean
}

const overlays = new WeakMap<HTMLElement, OverlayPress>()

// vOverlayClose 用在弹窗遮罩上，代替 @click.self：按下与松开都直接落在遮罩本身时才执行绑定的关闭函数，直接点遮罩照旧关闭。
// 在对话框里按下、拖选文字到遮罩上松开时，浏览器把 click 派发给两者共同的祖先也就是遮罩，@click.self 会关掉弹窗、丢掉没保存的
// 输入；在遮罩上按下、拖进对话框里松开同样不关。遮罩不可聚焦，键盘触发不了它本身的 click，不用另外处理
export const vOverlayClose: Directive<HTMLElement, () => void> = {
  mounted(element, binding) {
    const state: OverlayPress = { close: binding.value, pressed: false, released: false }
    overlays.set(element, state)
    element.addEventListener('pointerdown', (event) => {
      state.pressed = event.target === element
      state.released = false
    })
    element.addEventListener('pointerup', (event) => {
      state.released = state.pressed && event.target === element
    })
    element.addEventListener('click', (event) => {
      const dismiss = state.released && event.target === element
      state.pressed = false
      state.released = false
      if (dismiss) state.close()
    })
  },
  updated(element, binding) {
    const state = overlays.get(element)
    if (state) state.close = binding.value
  },
}
