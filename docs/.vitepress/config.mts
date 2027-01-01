import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { defineConfig } from 'vitepress'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const docsDir = path.resolve(__dirname, '..')
const repoRoot = path.resolve(docsDir, '..')

const enSidebar = [
  {
    text: 'Getting Started',
    items: [
      { text: 'Overview', link: '/' },
      { text: '5-Minute Quickstart', link: '/QUICKSTART' },
      { text: 'Plugin Development Guide', link: '/PLUGIN_GUIDE' }
    ]
  },
  {
    text: 'CLI Reference',
    items: [
      { text: 'Command Index (36 Commands)', link: '/CLI_REFERENCE' },
      { text: 'Workspace Lifecycle & Fleet', link: '/cli/lifecycle-fleet' },
      { text: 'Runtime, Channels & Web Console', link: '/cli/runtime-web' },
      { text: 'Governance, Approvals & Cost', link: '/cli/governance-cost' },
      { text: 'Reliability, Diagnostics & Routing', link: '/cli/reliability-diagnostics' },
      { text: 'Jobs, Tasks, Forge & Knowledge', link: '/cli/workforce-knowledge' },
      { text: 'Extensions & Remote Node', link: '/cli/extensions-node' }
    ]
  },
  {
    text: 'Architecture RFCs',
    items: [
      { text: 'Paper (arXiv:2612.50241)', link: 'https://arxiv.org/abs/2612.50241' },
      { text: 'RFC-001 Microkernel & Plugins', link: '/architecture/RFC-001-microkernel-and-plugins' },
      { text: 'RFC-002 Runtime Control Loop', link: '/architecture/RFC-002-runtime-control-loop' },
      { text: 'RFC-003 Direct Pi / omp Executor', link: '/architecture/RFC-003-pi-executor' },
      { text: 'RFC-004 Reliability & Knowledge Flywheel', link: '/architecture/RFC-004-reliability-and-knowledge-flywheel' }
    ]
  }
]

const zhSidebar = [
  {
    text: '快速开始',
    items: [
      { text: '概览', link: '/zh/' },
      { text: '5 分钟快速入门', link: '/zh/QUICKSTART' },
      { text: '非侵入式插件指南', link: '/zh/PLUGIN_GUIDE' }
    ]
  },
  {
    text: 'CLI 命令手册',
    items: [
      { text: '命令总览 (36 个命令)', link: '/zh/CLI_REFERENCE' },
      { text: '工作区生命周期与多工作区舰队', link: '/zh/cli/lifecycle-fleet' },
      { text: '运行时、渠道与 Web 控制台', link: '/zh/cli/runtime-web' },
      { text: '治理、人工审批与成本控制', link: '/zh/cli/governance-cost' },
      { text: '可靠性、诊断与路由评测', link: '/zh/cli/reliability-diagnostics' },
      { text: '后台任务、Forge 与知识飞轮', link: '/zh/cli/workforce-knowledge' },
      { text: '扩展组件与远端节点', link: '/zh/cli/extensions-node' }
    ]
  },
  {
    text: '架构设计与 RFC',
    items: [
      { text: '技术报告 (arXiv:2612.50241)', link: 'https://arxiv.org/abs/2612.50241' },
      { text: 'RFC-001 微内核与插件架构', link: '/zh/architecture/RFC-001-microkernel-and-plugins' },
      { text: 'RFC-002 运行时控制闭环', link: '/zh/architecture/RFC-002-runtime-control-loop' },
      { text: 'RFC-003 Pi / omp 直连执行器', link: '/zh/architecture/RFC-003-pi-executor' },
      { text: 'RFC-004 可靠性内核与知识飞轮', link: '/zh/architecture/RFC-004-reliability-and-knowledge-flywheel' }
    ]
  }
]

export default defineConfig({
  base: '/xtwin/',
  title: 'XTwin',
  description: 'A lightweight, pure-Go, pluggable AI Twin & Digital Workforce Hub',
  lastUpdated: true,
  cleanUrls: true,
  srcExclude: ['plans/**', 'assets/**', 'node_modules/**'],

  head: [
    ['link', { rel: 'icon', type: 'image/svg+xml', href: '/xtwin/logo-icon.svg' }],
    ['meta', { name: 'theme-color', content: '#4F8CFF' }]
  ],

  locales: {
    root: {
      label: 'English',
      lang: 'en-US',
      themeConfig: {
        nav: [
          { text: 'Quickstart', link: '/QUICKSTART' },
          { text: 'CLI Reference', link: '/CLI_REFERENCE' },
          { text: 'Plugin Guide', link: '/PLUGIN_GUIDE' },
          { text: 'Architecture', link: '/architecture/RFC-001-microkernel-and-plugins' },
          { text: 'Paper', link: 'https://arxiv.org/abs/2612.50241' }
        ],
        sidebar: enSidebar
      }
    },
    zh: {
      label: '简体中文',
      lang: 'zh-CN',
      link: '/zh/',
      themeConfig: {
        nav: [
          { text: '快速入门', link: '/zh/QUICKSTART' },
          { text: 'CLI 手册', link: '/zh/CLI_REFERENCE' },
          { text: '插件指南', link: '/zh/PLUGIN_GUIDE' },
          { text: '架构 RFC', link: '/zh/architecture/RFC-001-microkernel-and-plugins' },
          { text: '论文', link: 'https://arxiv.org/abs/2612.50241' }
        ],
        sidebar: zhSidebar,
        editLink: {
          pattern: 'https://github.com/double12gzh/xtwin/edit/main/docs/:path',
          text: '在 GitHub 上编辑此页'
        },
        docFooter: {
          prev: '上一页',
          next: '下一页'
        },
        outline: {
          level: [2, 3],
          label: '页面导航'
        },
        lastUpdated: {
          text: '最后更新于'
        },
        returnToTopLabel: '回到顶部',
        sidebarMenuLabel: '菜单',
        darkModeSwitchLabel: '主题'
      }
    }
  },

  themeConfig: {
    logo: '/logo.svg',
    i18nRouting: true,
    outline: {
      level: [2, 3]
    },
    search: {
      provider: 'local',
      options: {
        locales: {
          zh: {
            translations: {
              button: {
                buttonText: '搜索文档',
                buttonAriaLabel: '搜索文档'
              },
              modal: {
                noResultsText: '无法找到相关结果',
                resetButtonTitle: '清除查询条件',
                footer: {
                  selectText: '选择',
                  navigateText: '切换',
                  closeText: '关闭'
                }
              }
            }
          }
        }
      }
    },
    socialLinks: [
      { icon: 'github', link: 'https://github.com/double12gzh/xtwin' }
    ],
    editLink: {
      pattern: 'https://github.com/double12gzh/xtwin/edit/main/docs/:path',
      text: 'Edit this page on GitHub'
    },
    footer: {
      message: 'Released under the Apache-2.0 License.',
      copyright: 'Copyright © XTwin Contributors'
    }
  },

  markdown: {
    config(md) {
      const defaultFence = md.renderer.rules.fence?.bind(md.renderer.rules)
      md.renderer.rules.fence = (tokens, idx, options, env, self) => {
        const token = tokens[idx]
        if (token.info.trim() === 'mermaid') {
          return `<Mermaid code="${encodeURIComponent(token.content)}" />\n`
        }
        return defaultFence
          ? defaultFence(tokens, idx, options, env, self)
          : self.renderToken(tokens, idx, options)
      }

      md.core.ruler.after('inline', 'rewrite-repo-links', (state) => {
        const filePath =
          state.env?.path ||
          (state.env?.relativePath ? path.resolve(docsDir, state.env.relativePath) : '')
        if (!filePath) return

        const baseDir = path.dirname(filePath)
        for (const blockToken of state.tokens) {
          if (blockToken.type !== 'inline' || !blockToken.children) continue
          for (const child of blockToken.children) {
            if (child.type !== 'link_open') continue
            const hrefAttr = child.attrs?.find(([name]) => name === 'href')
            if (!hrefAttr) continue

            const rawHref = hrefAttr[1]
            if (
              !rawHref ||
              rawHref.startsWith('http://') ||
              rawHref.startsWith('https://') ||
              rawHref.startsWith('mailto:') ||
              rawHref.startsWith('#') ||
              rawHref.startsWith('/')
            ) {
              continue
            }

            const hashIdx = rawHref.indexOf('#')
            const queryIdx = rawHref.indexOf('?')
            const splitIdx =
              hashIdx === -1
                ? queryIdx
                : queryIdx === -1
                  ? hashIdx
                  : Math.min(hashIdx, queryIdx)
            const relPart = splitIdx === -1 ? rawHref : rawHref.slice(0, splitIdx)
            const suffix = splitIdx === -1 ? '' : rawHref.slice(splitIdx)
            if (!relPart) continue

            const resolved = path.resolve(baseDir, relPart)
            const insideDocs =
              resolved === docsDir || resolved.startsWith(docsDir + path.sep)
            const insideRepo =
              resolved === repoRoot || resolved.startsWith(repoRoot + path.sep)

            if (!insideDocs && insideRepo) {
              const relFromRepo = path
                .relative(repoRoot, resolved)
                .split(path.sep)
                .join('/')
              const kind = relPart.endsWith('/') ? 'tree' : 'blob'
              const trailingSlash = relPart.endsWith('/') && relFromRepo ? '/' : ''
              hrefAttr[1] = `https://github.com/double12gzh/xtwin/${kind}/main/${relFromRepo}${trailingSlash}${suffix}`
            }
          }
        }
      })
    }
  }
})
