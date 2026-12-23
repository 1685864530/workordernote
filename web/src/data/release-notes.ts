// 项目与迭代说明（仅保留当前版本）
export interface ReleaseNote {
  version: string
  date: string
  title: string
  items: string[]
}

export const PROJECT = {
  name: 'WorkOrderNote',
  displayName: '工作序记',
  slogan: '把重要的事，放心交给时间',
  builder: 'CyberZero',
} as const

export const UPSTREAM = {
  project: 'TechFunWay/reminders',
  url: 'https://github.com/TechFunWay/reminders',
  license: 'MIT',
  note: '本应用基于该项目衍生开发，遵循 MIT 许可；原项目的著作权与出处均予保留。',
} as const

const versionHistory: ReleaseNote[] = [
  {
    version: '0.55.0',
    date: '2026-12-21',
    title: '养车录上线、信用卡账单与卡片清晰度完善',
    items: [
      '**养车录**：固定页面与功能开关（默认开），支持保养、维修、改装、审车、保险、修车、装饰等记录，记录里程、花费、耗材、商家与备注；按车辆/类型筛选统计、按月分组、可编辑删除；数据按账号隔离并随双机同步。',
      '**信用卡账单**：新增账单打印，支持日期范围与隐藏 0 条记录，默认日期范围为本月。',
      '**仪式感卡片**：按实际背景自动适配文字与图标颜色，年份与「还有 / 天」不再叠透明度。',
      '**升级与数据安全**：偏好设置新增「升级软件是否会丢失数据」说明，保留数据目录时正常升级不会丢失数据。',
      '**设置菜单**：展开的设置菜单增加边框与圆角，深浅色下与背景区分更清晰。',
    ],
  },
]

export interface IterationTheme {
  title: string
  text: string
}

export const iterationThemes: IterationTheme[] = []

export interface ReleaseNoteEntry extends ReleaseNote {
  versions: string[]
}

function groupPatchReleases(notes: ReleaseNote[]): ReleaseNoteEntry[] {
  const groups: ReleaseNote[][] = []
  for (const note of notes) {
    const key = note.version.split('.').slice(0, 2).join('.')
    const last = groups[groups.length - 1]
    const lastKey = last?.[0]?.version.split('.').slice(0, 2).join('.')
    if (last && lastKey === key) last.push(note)
    else groups.push([note])
  }
  return groups.map((group) => {
    const newest = group[0]
    const base = group.find((n) => Number(n.version.split('.')[2] || 0) === 0) ?? newest
    const patches = group.filter((n) => n !== base)
    const items = [...base.items]
    for (const patch of patches.slice().reverse()) items.push(`**${patch.version}**：${patch.title}`)
    return {
      version: group.length > 1
        ? `${group[group.length - 1].version} – ${newest.version}`
        : newest.version,
      date: newest.date,
      title: base.title,
      items,
      versions: group.map((n) => n.version),
    }
  })
}

export const releaseNotes: ReleaseNoteEntry[] = groupPatchReleases(versionHistory)
export const releaseVersionCount = versionHistory.length
