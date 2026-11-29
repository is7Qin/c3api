// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// AC-11（前端部分）：captchaGate 的四状态真值表与 masterState 由 `node --test` 断言。
// 这两个函数是「页面该渲染什么」的唯一判据，回归代价极高（错一态 = 全员 400 或永久等待），
// 但它们没有 UI 依赖，所以走纯函数测试（本仓无组件测试设施）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import {
  CAPTCHA_PURPOSES,
  captchaGate,
  masterState,
  type CaptchaChallenge,
  type CaptchaPurpose,
} from './captcha-visibility.ts'

type Pages = CaptchaChallenge['pages']

const pages = (on: Partial<Pages> = {}): Pages => ({
  register: false,
  register_code: false,
  login: false,
  forgot_password: false,
  reset_password: false,
  ...on,
})
const one = (p: CaptchaPurpose): Pages => pages({ [p]: true } as Partial<Pages>)
const challenge = (p: Pages, available = true): CaptchaChallenge => ({
  available,
  provider: available ? 'turnstile' : '',
  sitekey: available ? 'sitekey' : '',
  pages: p,
})

describe('captchaGate 四状态真值表', () => {
  it('failed ⇒ misconfigured（服务端不可达时不能当 off）', () => {
    assert.equal(captchaGate(undefined, true, 'login'), 'misconfigured')
    assert.equal(captchaGate(challenge(one('login')), true, 'login'), 'misconfigured')
    assert.equal(captchaGate(challenge(pages()), true, 'register'), 'misconfigured')
  })

  it('!c ⇒ loading（加载中不渲染 widget、不报错）', () => {
    for (const p of CAPTCHA_PURPOSES) assert.equal(captchaGate(undefined, false, p), 'loading')
  })

  it('pages[p] === false ⇒ off', () => {
    for (const p of CAPTCHA_PURPOSES) assert.equal(captchaGate(challenge(pages()), false, p), 'off')
  })

  it('pages[p] && available ⇒ on', () => {
    for (const p of CAPTCHA_PURPOSES) assert.equal(captchaGate(challenge(one(p)), false, p), 'on')
  })

  it('pages[p] && !available ⇒ misconfigured（面开了但没有可用 provider）', () => {
    for (const p of CAPTCHA_PURPOSES) {
      assert.equal(captchaGate(challenge(one(p), false), false, p), 'misconfigured')
    }
  })

  it('全组合（32 面组合 × 5 面 × available 2 值）穷尽且互不串面', () => {
    for (let mask = 0; mask < 1 << CAPTCHA_PURPOSES.length; mask++) {
      const on = CAPTCHA_PURPOSES.filter((_, i) => (mask & (1 << i)) !== 0)
      const cfg = pages(Object.fromEntries(on.map(p => [p, true])) as Partial<Pages>)
      for (const available of [true, false]) {
        const c = challenge(cfg, available)
        for (const p of CAPTCHA_PURPOSES) {
          const expected = !on.includes(p) ? 'off' : available ? 'on' : 'misconfigured'
          assert.equal(captchaGate(c, false, p), expected, `mask=${mask} available=${available} p=${p}`)
        }
      }
    }
  })
})

describe('masterState（设置页两个按钮的显示态）', () => {
  it('没有配置 ⇒ none', () => {
    assert.equal(masterState(undefined), 'none')
  })

  it('5 面全关 ⇒ none', () => {
    assert.equal(masterState({ pages: pages() }), 'none')
  })

  it('只开一面 ⇒ some（不是 all，也不是 none）', () => {
    for (const p of CAPTCHA_PURPOSES) assert.equal(masterState({ pages: one(p) }), 'some')
  })

  it('开 4 面 ⇒ some', () => {
    assert.equal(masterState({ pages: pages({ register: true, register_code: true, login: true, forgot_password: true }) }), 'some')
  })

  it('5 面全开 ⇒ all', () => {
    assert.equal(masterState({ pages: pages(Object.fromEntries(CAPTCHA_PURPOSES.map(p => [p, true])) as Partial<Pages>) }), 'all')
  })
})
