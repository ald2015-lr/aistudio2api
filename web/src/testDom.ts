import { mock } from 'node:test'
import type { Component } from 'vue'

// 只给测试：够 Vue 挂载组件用的最小 DOM（没有布局与样式，也不解析 HTML），装进全局变量。组件的逻辑（请求、定时器、输入、按钮、卸载）
// 真的跑一遍；排版与真的浏览器行为不在这里测。要先导入它再导入 vue（vue 载入时就取 document），定时器用 node:test 的假时钟

type Listener = (event: FakeEvent) => void

export class FakeEvent {
  readonly type: string
  readonly key: string
  target: FakeNode | null = null
  currentTarget: FakeNode | null = null
  defaultPrevented = false
  readonly timeStamp = performance.now()
  constructor(type: string, init: { key?: string } = {}) {
    this.type = type
    this.key = init.key ?? ''
  }
  preventDefault(): void {
    this.defaultPrevented = true
  }
  stopPropagation(): void {}
}

class FakeTarget {
  private readonly listeners = new Map<string, Set<Listener>>()
  addEventListener(type: string, listener: Listener): void {
    const list = this.listeners.get(type) ?? new Set()
    this.listeners.set(type, list.add(listener))
  }
  removeEventListener(type: string, listener: Listener): void {
    this.listeners.get(type)?.delete(listener)
  }
  emit(event: FakeEvent): void {
    for (const listener of [...(this.listeners.get(event.type) ?? [])]) listener(event)
  }
}

export class FakeNode extends FakeTarget {
  parentNode: FakeNode | null = null
  childNodes: FakeNode[] = []
  data = ''
  get nextSibling(): FakeNode | null {
    const siblings = this.parentNode?.childNodes ?? []
    return siblings[siblings.indexOf(this) + 1] ?? null
  }
  get ownerDocument(): unknown {
    return documentTarget
  }
  get nodeValue(): string {
    return this.data
  }
  set nodeValue(value: string) {
    this.data = value
  }
  get isConnected(): boolean {
    return (this as FakeNode) === body || (this.parentNode?.isConnected ?? false)
  }
  insertBefore(child: FakeNode, anchor: FakeNode | null): FakeNode {
    child.remove()
    const at = anchor === null ? this.childNodes.length : this.childNodes.indexOf(anchor)
    this.childNodes.splice(at, 0, child)
    child.parentNode = this
    return child
  }
  appendChild(child: FakeNode): FakeNode {
    return this.insertBefore(child, null)
  }
  removeChild(child: FakeNode): FakeNode {
    child.remove()
    return child
  }
  remove(): void {
    if (this.parentNode === null) return
    this.parentNode.childNodes = this.parentNode.childNodes.filter((node) => node !== this)
    this.parentNode = null
  }
  get textContent(): string {
    return this.data + this.childNodes.map((child) => child.textContent).join('')
  }
  set textContent(value: string) {
    for (const child of [...this.childNodes]) child.remove()
    if (value !== '') this.appendChild(textNode(value))
  }
  getRootNode(): FakeNode {
    return this.parentNode?.getRootNode() ?? this
  }
}

function textNode(text: string): FakeNode {
  const node = new FakeNode()
  node.data = text
  return node
}

// FakeElement 的 value、checked、disabled 为属性（Vue 按“元素上有没有这个名字”决定写属性还是写特性），其余都是特性
export class FakeElement extends FakeNode {
  readonly attributes = new Map<string, string>()
  readonly style: Record<string, unknown> = { setProperty: () => {} }
  readonly tagName: string
  value = ''
  checked = false
  disabled = false
  className = ''
  scrollTop = 0
  scrollHeight = 0
  clientHeight = 0
  clientWidth = 0
  scrollWidth = 0
  readonly classList = { add: () => {}, remove: () => {}, contains: () => false }
  selected = false
  selectedIndex = -1
  constructor(tag: string) {
    super()
    this.tagName = tag.toUpperCase()
  }
  setAttribute(name: string, value: unknown): void {
    this.attributes.set(name, String(value))
  }
  getAttribute(name: string): string | null {
    return this.attributes.get(name) ?? null
  }
  hasAttribute(name: string): boolean {
    return this.attributes.has(name)
  }
  removeAttribute(name: string): void {
    this.attributes.delete(name)
  }
  // options 为 <select> 的选项
  get options(): FakeElement[] {
    return all((element) => element.tagName === 'OPTION', this)
  }
  getBoundingClientRect(): Record<string, number> {
    return { top: 0, left: 0, right: 0, bottom: 0, width: 0, height: 0 }
  }
  contains(node: FakeNode | null): boolean {
    for (let at = node; at !== null; at = at.parentNode) if (at === this) return true
    return false
  }
  focus(): void {}
  blur(): void {}
  scrollIntoView(): void {}
  querySelector(): null {
    return null
  }
  querySelectorAll(): never[] {
    return []
  }
}

const body = new FakeElement('body')

class FakeObserver {
  observe(): void {}
  unobserve(): void {}
  disconnect(): void {}
}

const documentTarget = Object.assign(new FakeTarget(), {
  body,
  documentElement: new FakeElement('html'),
  title: '',
  visibilityState: 'visible',
  activeElement: null,
  createElement: (tag: string) => new FakeElement(tag),
  createElementNS: (_: string, tag: string) => new FakeElement(tag),
  createTextNode: textNode,
  createComment: () => textNode(''),
  querySelector: (selector: string) => (selector === 'body' ? body : null),
  querySelectorAll: () => [],
})
const windowTarget = new FakeTarget()
const stored = new Map<string, string>()

Object.assign(globalThis, {
  window: globalThis,
  document: documentTarget,
  location: { protocol: 'https:', hostname: 'admin.example.com', pathname: '/' },
  innerWidth: 1280,
  innerHeight: 800,
  addEventListener: windowTarget.addEventListener.bind(windowTarget),
  removeEventListener: windowTarget.removeEventListener.bind(windowTarget),
  localStorage: {
    getItem: (key: string) => stored.get(key) ?? null,
    setItem: (key: string, value: string) => void stored.set(key, value),
    removeItem: (key: string) => void stored.delete(key),
    clear: () => stored.clear(),
  },
  getComputedStyle: () => ({}),
  Element: FakeElement,
  HTMLElement: FakeElement,
  SVGElement: class {},
  MathMLElement: class {},
  ShadowRoot: class {},
  Document: class {},
  Node: FakeNode,
  HTMLScriptElement: class {},
  HTMLLinkElement: class {},
  matchMedia: () => ({ matches: false, addEventListener: () => {}, removeEventListener: () => {} }),
  ResizeObserver: FakeObserver,
  requestAnimationFrame: (run: () => void) => setTimeout(run, 0),
  cancelAnimationFrame: (id: number) => clearTimeout(id),
})

// settle 等在途的请求与页面的更新跑完（setImmediate 不受假时钟影响）；时钟不走，只执行已经到时间的定时器（收起下拉框的动画帧等）
export async function settle(): Promise<void> {
  for (let round = 0; round < 40; round += 1) {
    await new Promise((resolve) => setImmediate(resolve))
    if (round % 10 === 9) mock.timers.tick(0)
  }
}

// advance 让假时钟走 ms 毫秒，每 250 毫秒等一次请求与页面的更新
export async function advance(ms: number): Promise<void> {
  for (let left = ms; left > 0; left -= 250) {
    mock.timers.tick(Math.min(250, left))
    await settle()
  }
}

// deferred 返回一个还没有结果的 Promise 与让它完成的函数
export function deferred<T = void>(): { promise: Promise<T>; resolve: (value: T) => void } {
  let resolve: (value: T) => void = () => {}
  const promise = new Promise<T>((done) => (resolve = done))
  return { promise, resolve }
}

// mount 把组件挂载到 body 上（属性可以是响应式对象，以 on 开头的是事件），返回卸载；errors 为组件抛出的错误，应当没有
export async function mount(
  component: Component,
  props: Record<string, unknown> = {},
): Promise<{ unmount: () => void; errors: unknown[] }> {
  const { createApp, h } = await import('vue')
  const root = document.createElement('div')
  document.body.appendChild(root)
  const app = createApp({ render: () => h(component, { ...props }) })
  const errors: unknown[] = []
  app.directive('tooltip', {})
  app.config.warnHandler = () => {}
  app.config.errorHandler = (error) => errors.push(error)
  app.mount(root)
  await settle()
  return {
    unmount: () => {
      app.unmount()
      document.body.textContent = ''
    },
    errors,
  }
}

// all 返回页面上（含传送到 body 的对话框）满足条件的元素
export function all(
  match: (element: FakeElement) => boolean,
  root: FakeNode = body,
): FakeElement[] {
  return root.childNodes.flatMap((node) => [
    ...(node instanceof FakeElement && match(node) ? [node] : []),
    ...all(match, node),
  ])
}

// byTestID 返回 data-testid 为 id 的元素，没有时为 undefined
export function byTestID(id: string): FakeElement | undefined {
  return all((element) => element.getAttribute('data-testid') === id)[0]
}

// button 返回文字为 text 的按钮
export function button(text: string): FakeElement | undefined {
  return all((element) => element.tagName === 'BUTTON' && element.textContent.trim() === text)[0]
}

// fire 在元素上触发一个事件；不能点的按钮点了没有反应，与浏览器相同
export function fire(element: FakeElement | undefined, type: string, key = ''): void {
  if (element === undefined) throw new Error(`no element for ${type}`)
  if (type === 'click' && element.disabled) return
  const event = new FakeEvent(type, { key })
  event.target = element
  event.currentTarget = element
  element.emit(event)
}

export function click(element: FakeElement | undefined): void {
  fire(element, 'click')
}

// fill 在输入框里填一个值（与用户输入一样触发 input）
export function fill(element: FakeElement | undefined, value: string): void {
  if (element === undefined) throw new Error('no input')
  element.value = value
  fire(element, 'input')
}

// tick 勾选或取消一个复选框
export function tick(element: FakeElement | undefined, checked: boolean): void {
  if (element === undefined) throw new Error('no checkbox')
  element.checked = checked
  fire(element, 'change')
}

// pressEscape 按 Esc（组件在 document 上监听）
export function pressEscape(): void {
  documentTarget.emit(new FakeEvent('keydown', { key: 'Escape' }))
}

// setVisibility 改窗口可见状态
export function setVisibility(state: 'visible' | 'hidden'): void {
  documentTarget.visibilityState = state
  documentTarget.emit(new FakeEvent('visibilitychange'))
}
