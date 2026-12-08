# 前端目录与命名约定

目标：组件化、页面化，JS 与 CSS 就近维护。当前仍是纯静态 ES Modules（无打包），
所有约定都不依赖构建工具。

## 目录

```
frontend/dist/
  app/          装配层：bootstrap、navigation、bindings、shortcuts（阶段 2 迁入）
  core/         基础能力，不依赖组件和页面
  components/   公共组件，每个组件一个目录
  pages/        页面，每个页面一个目录
  styles/       全局基础样式：tokens、base、utilities
  lib/          第三方库，保持原样
  index.html    DOM 骨架与资源入口
```

依赖方向固定：

```
core -> components -> pages -> app
```

- `core` 不 import `components` / `pages`。
- `components` 只依赖 `core`。
- 页面之间不互相 import，跨页调用走 services 或事件。
- 第三方 `lib/` 只能被页面/组件按需加载，不反向依赖业务代码。

## 组件

每个组件一个目录，JS 与 CSS 同名：

```
components/button/
  button.js
  button.css
```

- 组件样式优先放在 Shadow DOM 内（现状如此），外部只通过 CSS 变量定制。
- 如果组件使用全局样式（非 Shadow DOM），CSS 文件放同目录，类名统一前缀
  （例如 `.oc-btn-*`），不写外部布局（margin/position/grid）。
- 组件不得修改页面级容器。

过渡期保留旧路径转发文件：

```js
// components/oc-button.js
export * from './button/button.js';
```

所有 import 改完后删除转发文件。

## 页面

每个页面一个目录，页面 JS 与页面 CSS 同名：

```
pages/skills/
  skills.js
  skills.css
  skill-card.js      # 页面内子组件
  skill-card.css
```

- 页面 CSS 必须用页面根节点限定作用域，例如：

```css
#view-skills .skill-card { ... }
#view-skills .skill-filter-bar { ... }
```

- 无构建时样式仍通过 `index.html` 的 `<link>` 加载，但路径指向页面目录，
  并且规则不依赖加载顺序。
- 页面 JS 负责本页的数据加载、事件绑定和渲染，不导出给其他页面用；
  需要共享的能力放 `core` 或 services。

过渡期同样保留旧路径转发：

```js
// views/skill-manager.js
export * from '../pages/skills/skills.js';
```

## 全局样式

`styles/tokens.css`：颜色、间距、圆角、字体变量，只此一份。
`styles/base.css`：reset、全局字体、滚动条、原生控件兜底。
`styles/utilities.css`：少量通用工具类（可选）。

其余样式全部归属组件目录或页面目录，不再新增全局 CSS 文件。

## 命名

- 组件类名：`.oc-<组件>-` 前缀。
- 页面根节点：`#view-<page>`，页面内规则都挂在它下面。
- 事件：`data-action` 用短横线小写，如 `data-action="run"`。
- 过渡转发文件：文件头写清"已迁移到 X，所有 import 改完后删除"。

## 迁移状态

- 已完成：14 个组件目录；pages/chat、knowledge、models、omo、project-config、filebrowser、skills
- 已完成：tokens/base 抽离；knowledge/models/omo/filebrowser/chat 的 CSS 归位
- 旧转发文件已清理，所有 import 已指向新路径
- 待迁移：views/config-panel.js、views/mcp-config.js（设置页与 MCP 配置）
- 仍为全局：css/style.css（布局/导航/聊天骨架）、css/settings.css、css/misc.css、css/field.css
