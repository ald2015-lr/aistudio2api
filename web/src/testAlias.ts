import { register } from 'node:module'

// 只给测试：让 node --test 认得 '@/x' 这种写法（即 src/x.ts，页面里由 Vite 解析）与 .vue 文件（由 Vue 自带的编译器编译，与 Vite 用的
// 是同一个；样式不管），能真的导入 api.ts 与组件。先导入它、再用 await import('./x.ts') 载入要测的模块（静态导入在它之前就解析了）。
// 浏览器用的全局变量由各个测试自己补，挂载组件用 testDom.ts
const source = new URL('./', import.meta.url).href
register(
  `data:text/javascript,${encodeURIComponent(`
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { fileURLToPath } from 'node:url'
const source = ${JSON.stringify(source)}
export async function resolve(specifier, context, next) {
  if (!specifier.startsWith('@/')) return next(specifier, context)
  const path = specifier.slice(2)
  return next(new URL(path.endsWith('.vue') ? path : path + '.ts', source).href, context)
}
export async function load(url, context, next) {
  if (!url.endsWith('.vue')) return next(url, context)
  const { compileScript, parse } = createRequire(source)('@vue/compiler-sfc')
  const { descriptor, errors } = parse(readFileSync(fileURLToPath(url), 'utf8'), { filename: url })
  if (errors.length > 0) throw errors[0]
  const { content } = compileScript(descriptor, {
    id: url,
    inlineTemplate: true,
    templateOptions: { compilerOptions: { hoistStatic: false } },
  })
  return { format: 'module-typescript', source: content, shortCircuit: true }
}`)}`,
)
