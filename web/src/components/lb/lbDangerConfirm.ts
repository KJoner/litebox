import { defineComponent, h, ref, type Ref, type VNode } from 'vue'
import { Modal, Switch } from 'ant-design-vue'

/**
 * 危险确认 —— 影响范围永远是逐条列表,不写成一段话。
 *
 * 摩擦分档按「能不能撤回」定,不按操作听起来吓不吓人:
 *   普通确认        可逆且后果局限   停用用户 / 恢复
 *   lbDangerConfirm 可逆但影响面大   重启服务 / 部署 / 重新生成订阅地址
 *   LbNameConfirm   不可逆           删除用户 / 删除节点 / 卸载服务 / 重置主机密钥
 *
 * 为什么不把输入名称合进这里:一旦合并,重启这类可逆操作也要打字,
 * 管理员很快会变成无脑复制粘贴,真正不可逆的四个反而失去警示作用。
 *
 * UI 2.0:弹窗规格由 antd-tune.css 给 Modal.confirm(圆角 14、--shadow-lg、按钮右对齐),
 * 影响范围是语义浅底 + 细描边的条。颜色与字号全走 CSS 变量,深色模式下自动换。
 */
export interface LbDangerConfirmOptions {
  title: string
  /**
   * 逐条影响。每条一句话,主语明确。
   *
   * 支持 `**加粗**`:这几段话往往有一句是「真正会发生什么」,
   * 其余是铺垫,而管理员在确认框上停留的时间以秒计。
   * **不接 v-html** —— 这里的文案有一部分带节点名与用户填的展示名,
   * 拼进 innerHTML 就是一条从数据库到 DOM 的注入路径,而这个弹窗恰好
   * 是管理员最不会怀疑的地方。所以只认这一种标记,自己切段成文本节点。
   */
  impacts: string[]
  okText?: string
  cancelText?: string
  /** 非破坏性动作(如停用)用 primary,破坏性用 danger */
  okType?: 'primary' | 'danger'
  /** 影响范围之后的补充说明 */
  footer?: string
  /**
   * 确认框里的一个开关(比如「下发后做真实拨测」),确认时它的值作为 onOk 的参数交回去。
   * 关着时显示 offHint —— 关掉一项检查的代价要在点确认之前就看得见,而不是事后在记录里才发现。
   */
  option?: LbConfirmOption
  fields?: () => VNode
  onOk: (optionValue: boolean) => void | Promise<unknown>
}

export interface LbConfirmOption {
  label: string
  /** 默认开着还是关着 */
  defaultValue: boolean
  /** 开着时的说明(可选) */
  onHint?: string
  /** 关着时的说明 —— 写清关掉之后少了什么 */
  offHint?: string
}

/**
 * 开关自成一个组件:状态在它自己的渲染里读,切换时只重画这一块。
 * Modal.confirm 的 content 什么时候重新求值由 AntD 决定,不能指望它跟着一个 ref 变。
 */
function optionRow(opt: LbConfirmOption, state: Ref<boolean>) {
  return defineComponent({
    name: 'LbConfirmOptionRow',
    setup() {
      return () => {
        const hint = state.value ? opt.onHint : opt.offHint
        return h('div', { style: 'display:flex;flex-direction:column;gap:6px' }, [
          h('label', { style: 'display:flex;align-items:center;gap:8px;cursor:pointer;font-size:var(--fs-sm)' }, [
            h(Switch, {
              size: 'small',
              checked: state.value,
              'onUpdate:checked': (v: boolean | string | number) => {
                state.value = !!v
              },
            }),
            h('span', { style: 'color:var(--text);font-weight:500' }, opt.label),
          ]),
          hint
            ? h(
                'div',
                {
                  style: state.value
                    ? 'font-size:var(--fs-xs);line-height:1.7;color:var(--text2)'
                    : 'font-size:var(--fs-xs);line-height:1.7;color:var(--warn)',
                },
                emphasize(hint),
              )
            : null,
        ])
      }
    },
  })
}

export function lbDangerConfirm(o: LbDangerConfirmOptions) {
  const danger = (o.okType ?? 'danger') === 'danger'
  const tone = danger ? 'var(--bad)' : 'var(--warn)'
  const toneBg = danger ? 'var(--bad-bg)' : 'var(--warn-bg)'
  const toneBorder = danger ? 'var(--bad-border)' : 'var(--warn-border)'
  const optionState = ref(o.option?.defaultValue ?? false)
  const OptionRow = o.option ? optionRow(o.option, optionState) : null

  Modal.confirm({
    title: o.title,
    width: 460,
    okText: o.okText ?? '确认',
    cancelText: o.cancelText ?? '取消',
    okType: danger ? 'danger' : 'primary',
    // 危险确认打开时焦点落在「取消」,不落在破坏性主按钮。
    autoFocusButton: 'cancel',
    icon: null,
    wrapClassName: 'lb-sheet--confirm',
    content: () =>
      h('div', { style: 'display:flex;flex-direction:column;gap:12px' }, [
        h(
          'div',
          {
            style: `background:${toneBg};border:1px solid ${toneBorder};border-radius:var(--r-group);padding:10px 14px`,
          },
          [
            h(
              'div',
              {
                style: `font-size:var(--fs-xs);font-weight:600;margin-bottom:4px;color:${tone}`,
              },
              '影响范围',
            ),
            h(
              'div',
              { style: 'font-size:var(--fs-sm);line-height:1.75;color:var(--text)' },
              o.impacts.map((t) => h('div', ['· ', ...emphasize(t)])),
            ),
          ],
        ),
        o.footer
          ? h('div', { style: 'font-size:var(--fs-sm);line-height:1.7;color:var(--text2)' }, emphasize(o.footer))
          : null,
        OptionRow ? h(OptionRow) : null,
        o.fields?.(),
      ]),
    onOk: () => o.onOk(optionState.value),
  })
}

/**
 * 把 `**...**` 切成文本节点与 <b>,其余原样。
 *
 * 落单的 `**` 原样留着,不当成标记的开头 —— 吞掉它会让一句话在弹窗里
 * 少几个字符,而作者对着源码怎么看都看不出哪里少了。
 */
function emphasize(text: string) {
  const parts = text.split('**')
  // 奇数个分隔符意味着有一个没配对,那时整句按原文出。
  if (parts.length % 2 === 0) return [text]
  return parts.map((p, i) => (i % 2 === 1 ? h('b', p) : p))
}
