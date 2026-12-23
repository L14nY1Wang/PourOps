import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const scriptSrc = fs.readFileSync(path.join(__dirname, '../static/js/pos-loyalty.js'), 'utf8');

// 1. 纯辅助函数回归测试
const mod = { exports: {} };
vm.runInNewContext(scriptSrc, { module: mod, exports: mod.exports });
const { money, buildMemberMeta, buildPreviewSummary } = mod.exports;

assert.equal(money(4500), '¥ 45');
assert.equal(money(4550), '¥ 45.50');

const meta = buildMemberMeta({
  tier_name: '黑金会员',
  tier_discount_text: '9折',
  balance_text: '¥ 280',
  points: 350,
  active_pass: {
    plan_name: '31天畅饮月卡',
    benefit_type: 'free_quota',
    remaining_today: 1,
  },
});
assert.match(meta, /黑金会员 \(9折\)/);
assert.match(meta, /余额 ¥ 280/);
assert.match(meta, /350 积分/);
assert.match(meta, /今日剩 1 杯/);

const discountOnlyMeta = buildMemberMeta({
  balance_text: '¥ 120',
  points: 50,
  active_pass: {
    plan_name: '85折月卡',
    benefit_type: 'discount',
    discount_text: '85折',
  },
});
assert.match(discountOnlyMeta, /85折月卡 \(85折\)/);
assert.doesNotMatch(discountOnlyMeta, /今日剩/);

const hybridMeta = buildMemberMeta({
  balance_text: '¥ 120',
  points: 50,
  active_pass: {
    plan_name: '尊享混合月卡',
    benefit_type: 'hybrid',
    remaining_today: 2,
    discount_text: '9折',
  },
});
assert.match(hybridMeta, /尊享混合月卡 · 今日剩 2 杯 \/ 9折/);

const summary = buildPreviewSummary({
  discount_label: '31天畅饮月卡免1杯 + 黑金会员(9折)',
  discount_cents: 6200,
  balance_paid_cents: 2000,
  external_paid_cents: 1800,
  points_earned: 38,
}, 'cash');
assert.deepEqual(Array.from(summary), [
  '31天畅饮月卡免1杯 + 黑金会员(9折)',
  '共省 ¥ 62',
  '储值扣 ¥ 20 + 现金补差 ¥ 18',
  '返 38 积分',
]);

const ffOnlySummary = buildPreviewSummary({
  discount_label: '精酿畅饮畅饮记账2杯',
  discount_cents: 8000,
  free_flow_discount_cents: 8000,
});
assert.deepEqual(Array.from(ffOnlySummary), ['精酿畅饮畅饮记账2杯']);

// 2. 最小 DOM 垫片验证防抖预览与过期响应丢弃
class FakeClassList {
  constructor(el) { this.el = el; }
  _arr() { return (this.el.className || '').split(/\s+/).filter(Boolean); }
  add(c) { const a = this._arr(); if (!a.includes(c)) { a.push(c); this.el.className = a.join(' '); } }
  remove(c) { this.el.className = this._arr().filter(x => x !== c).join(' '); }
  contains(c) { return this._arr().includes(c); }
  toggle(c, on) { const want = on === undefined ? !this.contains(c) : !!on; want ? this.add(c) : this.remove(c); return want; }
}

class FakeNode {
  constructor(tag, id = '') {
    this.tagName = tag.toUpperCase();
    this.id = id;
    this.className = '';
    this.dataset = {};
    this.value = '';
    this._checked = false;
    this._radioGroup = null;
    this.disabled = false;
    this.readOnly = false;
    this.hidden = false;
    this.children = [];
    this.attrs = {};
    this.listeners = {};
    this._text = '';
    this.classList = new FakeClassList(this);
  }
  get checked() { return this._checked; }
  set checked(v) {
    this._checked = Boolean(v);
    if (this._checked && this._radioGroup) {
      this._radioGroup.forEach(r => { if (r !== this) r._checked = false; });
    }
  }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  dispatch(type, ev = {}) {
    let defaultPrevented = Boolean(ev.defaultPrevented);
    const eventObj = {
      target: this,
      ...ev,
      get defaultPrevented() { return defaultPrevented; },
      preventDefault() { defaultPrevented = true; },
    };
    (this.listeners[type] || []).forEach(fn => fn(eventObj));
    return eventObj;
  }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  removeAttribute(k) { delete this.attrs[k]; }
  click() {
    if (this.disabled) return;
    this.dispatch('click');
  }
  reset() {
    this._resetCount = (this._resetCount || 0) + 1;
  }
  appendChild(n) { this.children.push(n); return n; }
  append(...ns) { ns.forEach(n => this.appendChild(n)); }
  replaceChildren(...ns) { this.children = [...ns]; }
  querySelectorAll(sel) {
    if (sel === 'input[name="items"]:checked') return this.checkedItems || [];
    if (sel === 'input[name="method"]:checked') return (this.methods || []).filter(m => m.checked);
    if (sel === 'input[name="method"]') return this.methods || [];
    if (sel === 'input[name="method"][value="qr"]') return (this.methods || []).filter(m => m.value === 'qr');
    if (sel === 'input[name="method"][value="balance"]') return (this.methods || []).filter(m => m.value === 'balance');
    if (sel === '[data-preset-pay]') return this.presetButtons || [];
    if (sel === '[data-retry-preview]') return this.children.filter(c => c.dataset && c.dataset.retryPreview === '1');
    if (sel === 'option[value="balance"]') return this.optionsMap && this.optionsMap[sel] ? [this.optionsMap[sel]] : [];
    return [];
  }
  querySelector(sel) {
    const arr = this.querySelectorAll(sel);
    return arr[0] || null;
  }
  get textContent() { return this._text + this.children.map(c => c.textContent).join(''); }
  set textContent(v) { this._text = String(v); this.children = []; }
}

const byId = new Map();
const mk = (tag, id) => {
  const n = new FakeNode(tag, id);
  if (id) byId.set(id, n);
  return n;
};

const side = mk('aside');
side.dataset.orderId = '88';
const form = mk('form', 'pay-form');
const itemBox = mk('input');
itemBox.value = '101';
itemBox.checked = true;
form.checkedItems = [itemBox];
const qrMethod = mk('input');
qrMethod.value = 'qr';
const balanceMethod = mk('input');
balanceMethod.value = 'balance';
const methodGroup = [qrMethod, balanceMethod];
qrMethod._radioGroup = methodGroup;
balanceMethod._radioGroup = methodGroup;
qrMethod.checked = true;
form.methods = methodGroup;

const selTotal = mk('strong', 'sel-total');
const selGross = mk('span', 'sel-gross');
const expInput = mk('input', 'expected-total-cents');
const expExtInput = mk('input', 'expected-external-cents');
const payBtn = mk('button', 'pay-btn');
const previewBadges = mk('div', 'preview-badges');
const previewErr = mk('p', 'preview-err');
previewErr.hidden = true;
const memberBarErr = mk('p', 'member-bar-err');
memberBarErr.hidden = true;
const memberIdInput = mk('input', 'member-id-input');
const passIdInput = mk('input', 'pass-id-input');
const usePassCheck = mk('input', 'use-pass-check');
const passRow = mk('div', 'loyalty-pass-row');
const useBalanceCheck = mk('input', 'use-balance-check');
const balanceRow = mk('div', 'loyalty-balance-row');
const searchInput = mk('input', 'member-search-input');
const searchMenu = mk('div', 'member-search-results');
searchMenu.hidden = true;
const unbindBtn = mk('button', 'member-unbind-btn');
const toggleBtn = mk('button', 'toggle-loyalty-panel');
const toggleState = mk('span', 'toggle-loyalty-state');
toggleState.textContent = '展开';
const loyaltyPanel = mk('div', 'loyalty-panel');
loyaltyPanel.hidden = true;

const modal = mk('dialog', 'member-modal');
const modalForm = mk('form', 'member-modal-form');
mk('h3', 'member-modal-title');
const modalErr = mk('p', 'member-modal-err');
modalErr.hidden = true;
const modalModeInput = mk('input', 'modal-mode-input');
const modalIdemInput = mk('input', 'modal-idem-input');
const modalNameInput = mk('input', 'modal-member-name');
const modalPhoneInput = mk('input', 'modal-member-phone');
const payAmtInput = mk('input', 'modal-pay-amount');
const bonusAmtInput = mk('input', 'modal-bonus-amount');
bonusAmtInput.readOnly = true;
mk('select', 'modal-pass-plan');
const passMethodSelect = mk('select', 'modal-pass-method');
const passBalanceOpt = mk('option');
passBalanceOpt.value = 'balance';
passMethodSelect.optionsMap = { 'option[value="balance"]': passBalanceOpt };
const modalSubmitBtn = mk('button', 'member-modal-submit');
const closeModalBtn = mk('button');
const preset300Btn = mk('button');
preset300Btn.dataset.presetPay = '300';
preset300Btn.dataset.presetBonus = '20';
modal.presetButtons = [preset300Btn];

const openQuickModalBtn = mk('button');
openQuickModalBtn.dataset.openMemberModal = 'quick';
const openRechargeModalBtn = mk('button');
openRechargeModalBtn.dataset.openMemberModal = 'recharge';
const openPassModalBtn = mk('button');
openPassModalBtn.dataset.openMemberModal = 'pass';

const seedEl = mk('script', 'bound-member-json');
seedEl.textContent = JSON.stringify({
  id: 9,
  name: '测试会员',
  phone: '138****8000',
  balance_cents: 0,
  points: 0,
  active_pass: { id: 77, plan_name: '月卡', benefit_type: 'free_quota', remaining_today: 1 },
});

let requests = [];
const mkJSONResp = (ok, obj, status = ok ? 200 : 400) => ({
  ok,
  status,
  text: async () => JSON.stringify(obj),
  json: async () => obj,
});
const fakeFetch = (url, opts) => new Promise((resolve, reject) => {
  requests.push({
    url,
    headers: (opts && opts.headers) || {},
    body: opts && opts.body ? String(opts.body) : '',
    signal: opts && opts.signal ? opts.signal : null,
    resolve,
    reject,
  });
});

class FakeFormData {
  constructor() {}
  get(name) {
    if (name === 'name') return modalNameInput.value;
    if (name === 'phone') return modalPhoneInput.value;
    if (name === 'pay_amount') return payAmtInput.value;
    if (name === 'bonus_amount') return bonusAmtInput.value;
    if (name === 'idempotency_key') return modalIdemInput.value;
    if (name === 'pass_method') return passMethodSelect.value || 'qr';
    if (name === 'recharge_method') return 'qr';
    return '';
  }
}

async function waitForRequests(expectedCount, timeoutMs = 1000) {
  const deadline = Date.now() + timeoutMs;
  while (requests.length < expectedCount) {
    if (Date.now() > deadline) {
      throw new Error(`timed out waiting for request #${expectedCount}, got ${requests.length}`);
    }
    await new Promise(r => setTimeout(r, 10));
  }
}

const win = {
  PourOpsPosLoyalty: null,
};
const doc = {
  readyState: 'complete',
  getElementById: id => byId.get(id) || null,
  querySelector: sel => (sel === '.side[data-order-id]' ? side : null),
  querySelectorAll: sel => {
    if (sel === '[data-open-member-modal]') return [openQuickModalBtn, openRechargeModalBtn, openPassModalBtn];
    if (sel === '[data-close-member-modal]') return [closeModalBtn];
    return [];
  },
  createElement: tag => new FakeNode(tag),
  addEventListener: () => {},
};

vm.runInNewContext(scriptSrc, {
  window: win,
  document: doc,
  fetch: fakeFetch,
  AbortController,
  FormData: FakeFormData,
  URLSearchParams,
  setTimeout,
  clearTimeout,
});

assert.ok(win.PourOpsPosLoyalty && typeof win.PourOpsPosLoyalty.refresh === 'function');
assert.equal(payBtn.disabled, true, '#pay-btn must be disabled while preview is scheduled/in-flight');
assert.equal(payBtn.textContent, '算价中…');

// 触发两次连续预览请求，让第 2 次先返回（3800），第 1 次后返回（9999）；过期响应必须被丢弃！
await waitForRequests(1);
assert.equal(requests.length, 1);
assert.equal(payBtn.disabled, true);
assert.equal(payBtn.textContent, '算价中…');
assert.match(requests[0].body, /pass_id=77/, 'checked pass must send pass_id');

// M1 回归：取消勾选月卡后，pass_id 不得再随预览提交
usePassCheck.checked = false;
win.PourOpsPosLoyalty.refresh();
await waitForRequests(2);
assert.equal(requests.length, 2);
assert.equal(payBtn.disabled, true);
assert.equal(payBtn.textContent, '算价中…');
assert.doesNotMatch(requests[1].body, /pass_id=/, 'unchecked pass must omit pass_id');
assert.equal(passIdInput.value, '');

requests[1].resolve(mkJSONResp(true, {
  pricing: {
    amount_cents: 3800,
    gross_cents: 4500,
    discount_cents: 700,
    balance_paid_cents: 2000,
    external_paid_cents: 1800,
    discount_label: '85折',
  },
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(expInput.value, '3800');
assert.equal(expExtInput.value, '1800', 'expected_external_cents must reflect pricing.external_paid_cents');
assert.equal(selTotal.textContent, '¥ 38');
assert.equal(payBtn.disabled, false);

requests[0].resolve(mkJSONResp(true, {
  pricing: { amount_cents: 9999, gross_cents: 9999, discount_cents: 0, external_paid_cents: 9999 },
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(expInput.value, '3800', 'stale preview response must be ignored');
assert.equal(expExtInput.value, '1800', 'stale preview response must not overwrite expected_external_cents');
assert.equal(selTotal.textContent, '¥ 38');

// 3. 在途算价期间取消勾选全部行：必须递增 previewSeq，阻止迟到响应覆盖小计或重新启用结账按钮
const reqBeforeUncheck = requests.length;
win.PourOpsPosLoyalty.refresh();
await waitForRequests(reqBeforeUncheck + 1);
const lateUncheckReq = requests[requests.length - 1];
assert.equal(payBtn.disabled, true);
assert.equal(payBtn.textContent, '算价中…');

form.checkedItems = [];
selTotal.textContent = '¥ 0';
payBtn.disabled = true;
payBtn.textContent = '先勾选要结的行';
win.PourOpsPosLoyalty.refresh();
await new Promise(r => setTimeout(r, 20));
assert.equal(lateUncheckReq.signal.aborted, true, 'unchecking all items must abort in-flight preview');
assert.equal(expInput.value, '0');
assert.equal(expExtInput.value, '0');

lateUncheckReq.resolve(mkJSONResp(true, {
  pricing: { amount_cents: 5600, gross_cents: 5600, discount_cents: 0, external_paid_cents: 5600 },
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(selTotal.textContent, '¥ 0', 'late preview after unchecking all must not overwrite #sel-total');
assert.equal(expInput.value, '0');
assert.equal(expExtInput.value, '0');
assert.equal(payBtn.disabled, true, 'late preview after unchecking all must not re-enable #pay-btn');
assert.equal(payBtn.textContent, '先勾选要结的行');
form.checkedItems = [itemBox];

// 4. 较新算价已成功时，旧算价的非 Abort 网络异常必须被忽略（不得禁用结账按钮或显示错误）
const reqBeforeStaleErr = requests.length;
win.PourOpsPosLoyalty.refresh();
await waitForRequests(reqBeforeStaleErr + 1);
const staleRejectReq = requests[requests.length - 1];

win.PourOpsPosLoyalty.refresh();
await waitForRequests(reqBeforeStaleErr + 2);
const newerOkReq = requests[requests.length - 1];

newerOkReq.resolve(mkJSONResp(true, {
  pricing: { amount_cents: 4200, gross_cents: 4200, discount_cents: 0, external_paid_cents: 4200 },
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(payBtn.disabled, false);
assert.equal(previewErr.hidden, true);
assert.equal(selTotal.textContent, '¥ 42');

staleRejectReq.reject(new TypeError('Failed to fetch'));
await new Promise(r => setTimeout(r, 10));
assert.equal(payBtn.disabled, false, 'stale non-Abort rejection must not disable #pay-btn');
assert.equal(previewErr.hidden, true, 'stale non-Abort rejection must not show #preview-err');
assert.equal(previewErr.textContent, '');
assert.equal(selTotal.textContent, '¥ 42');

// 5. 收款方式为储值时勾选「优先扣储值余额」，收款方式必须自动切回扫码
balanceMethod.checked = true;
assert.equal(qrMethod.checked, false);
const reqBeforeMix = requests.length;
useBalanceCheck.checked = true;
useBalanceCheck.dispatch('change');
assert.equal(qrMethod.checked, true, 'checking use_balance while method=balance must switch radio to qr');
assert.equal(balanceMethod.checked, false);
await waitForRequests(reqBeforeMix + 1);
const mixReq = requests[requests.length - 1];
assert.match(mixReq.body, /method=qr/);
assert.match(mixReq.body, /use_balance=1/);
mixReq.resolve(mkJSONResp(true, {
  pricing: {
    amount_cents: 2000,
    gross_cents: 2000,
    discount_cents: 0,
    balance_paid_cents: 2000,
    external_paid_cents: 0,
  },
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(expInput.value, '2000');
assert.equal(expExtInput.value, '0', 'external_paid_cents=0 must not fall back to amount_cents');
useBalanceCheck.checked = false;

// 6. 店员充值弹框（bonusAmtInput.readOnly = true）：选档位填充赠金，手改金额清零，改回档位恢复
bonusAmtInput.readOnly = true;
preset300Btn.click();
assert.equal(payAmtInput.value, '300');
assert.equal(bonusAmtInput.value, '20');

payAmtInput.value = '200';
payAmtInput.dispatch('input');
assert.equal(bonusAmtInput.value, '0', 'manual pay_amount edit must reset readonly bonus_amount to 0');

payAmtInput.value = '300';
payAmtInput.dispatch('input');
assert.equal(bonusAmtInput.value, '20', 'editing pay_amount back to preset must restore preset bonus_amount');

// 7. 快捷建档弹框禁用储值购卡选项时，必须把 passMethodSelect 从 balance 重置为 qr
openPassModalBtn.click();
assert.equal(passBalanceOpt.disabled, false);
passMethodSelect.value = 'balance';

openQuickModalBtn.click();
assert.equal(passBalanceOpt.disabled, true, 'quick-create modal must disable balance option');
assert.equal(passMethodSelect.value, 'qr', 'quick-create modal must reset passMethodSelect from balance to qr');

// 8. 优惠面板展开/收起交互与 [hidden] CSS 规则与单人畅饮模板守护
assert.equal(loyaltyPanel.hidden, true);
assert.equal(toggleBtn.attrs['aria-expanded'], 'false');
assert.equal(toggleState.textContent, '展开');

toggleBtn.click();
assert.equal(loyaltyPanel.hidden, false);
assert.equal(toggleBtn.attrs['aria-expanded'], 'true');
assert.equal(toggleState.textContent, '收起');

toggleBtn.click();
assert.equal(loyaltyPanel.hidden, true);
assert.equal(toggleBtn.attrs['aria-expanded'], 'false');
assert.equal(toggleState.textContent, '展开');

const posHtml = fs.readFileSync(path.join(__dirname, '../templates/pos/pos.html'), 'utf8');
assert.match(posHtml, /\[hidden\]\{display:none!important\}/);
assert.match(posHtml, /id="member-bar-err"/);
assert.match(posHtml, /id="expected-external-cents"/);
assert.doesNotMatch(posHtml, /freeflow-add-form/, 'single-person free-flow must not render add-headcount form');
assert.doesNotMatch(posHtml, /ff-start-headcount/, 'single-person free-flow must not render headcount input');

// 9. 畅饮记账按钮文案回归验证
const reqBeforeFF = requests.length;
win.PourOpsPosLoyalty.refresh();
await waitForRequests(reqBeforeFF + 1);
requests[requests.length - 1].resolve(mkJSONResp(true, {
  pricing: {
    amount_cents: 0,
    gross_cents: 8000,
    discount_cents: 8000,
    free_flow_discount_cents: 8000,
    free_flow_cups: 2,
    discount_label: '精酿畅饮畅饮记账2杯',
  },
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(payBtn.textContent, '畅饮记账 2 杯（¥0 · 不关台）');
assert.equal(payBtn.disabled, false);

// 10. L7 & 会员条错误隔离回归：bindMember 失败展示在 #member-bar-err 且不禁用 #pay-btn
assert.equal(previewErr.hidden, true);
const reqBeforeBindLogin = requests.length;
unbindBtn.click();
await waitForRequests(reqBeforeBindLogin + 1);
const bindLoginReq = requests[requests.length - 1];
bindLoginReq.resolve({ ok: true, text: async () => '<html>login</html>' });
await new Promise(r => setTimeout(r, 10));
assert.equal(memberBarErr.hidden, false);
assert.match(memberBarErr.textContent, /刷新页面重试/);
assert.equal(previewErr.hidden, true, 'member bind error should display in #member-bar-err rather than #preview-err');
assert.equal(payBtn.disabled, false, 'member bind error must not disable #pay-btn');

const reqBeforeBindApiErr = requests.length;
unbindBtn.click();
await waitForRequests(reqBeforeBindApiErr + 1);
const bindApiErrReq = requests[requests.length - 1];
bindApiErrReq.resolve(mkJSONResp(false, { error: '会员已停用' }));
await new Promise(r => setTimeout(r, 10));
assert.equal(memberBarErr.hidden, false);
assert.equal(memberBarErr.textContent, '会员已停用');
assert.equal(previewErr.hidden, true);
assert.equal(payBtn.disabled, false);

// 11. 清空或缩短会员检索词：必须取消/忽略在途旧检索响应，保持检索菜单关闭且不渲染旧结果
const reqBeforeSearchClear = requests.length;
searchInput.value = '1380';
searchInput.dispatch('input');
await waitForRequests(reqBeforeSearchClear + 1);
const clearSearchReq = requests[requests.length - 1];
assert.match(clearSearchReq.url, /\/pos\/members\/search\?q=1380$/);

searchInput.value = '';
searchInput.dispatch('input');
assert.equal(clearSearchReq.signal.aborted, true, 'clearing search input must abort in-flight search');
assert.equal(searchMenu.hidden, true);

clearSearchReq.resolve(mkJSONResp(true, {
  members: [{ id: 12, name: '迟到会员', phone: '138****8000', balance_cents: 0, points: 0 }],
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(searchMenu.hidden, true, 'stale search response after clearing input must keep menu closed');
assert.equal(searchMenu.children.length, 0);

const reqBeforeSearchShort = requests.length;
searchInput.value = '1380';
searchInput.dispatch('input');
await waitForRequests(reqBeforeSearchShort + 1);
const shortSearchReq = requests[requests.length - 1];
assert.match(shortSearchReq.url, /\/pos\/members\/search\?q=1380$/);

searchInput.value = '13';
searchInput.dispatch('input');
assert.equal(shortSearchReq.signal.aborted, true, 'shortening search input must abort in-flight search');
assert.match(searchMenu.textContent, /请输入至少 4 位/);

searchInput.dispatch('keydown', { key: 'Escape' });
assert.equal(searchMenu.hidden, true);

shortSearchReq.resolve(mkJSONResp(true, {
  members: [{ id: 13, name: '旧搜索会员', phone: '138****8001', balance_cents: 0, points: 0 }],
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(searchMenu.hidden, true, 'stale search response after shortening input must keep menu closed');
assert.doesNotMatch(searchMenu.textContent, /旧搜索会员/);

// 12. 请求头统一带 Accept/X-Requested-With，且正确识别 401 登录过期 JSON
assert.equal(requests[0].headers.Accept, 'application/json');
assert.equal(requests[0].headers['X-Requested-With'], 'fetch');
assert.equal(shortSearchReq.headers.Accept, 'application/json');
assert.equal(shortSearchReq.headers['X-Requested-With'], 'fetch');

const reqBefore401 = requests.length;
win.PourOpsPosLoyalty.refresh();
await waitForRequests(reqBefore401 + 1);
requests[requests.length - 1].resolve(mkJSONResp(false, { error: '登录已过期' }, 401));
await new Promise(r => setTimeout(r, 10));
assert.equal(previewErr.hidden, false);
assert.match(previewErr.textContent, /登录已过期.*重新登录/);
assert.equal(previewErr.querySelectorAll('[data-retry-preview]').length, 0, '401 auth error should not show retry button');
assert.equal(payBtn.disabled, true);

// 13. /preview 失败时渲染「重试算价」按钮，点击后重新发起算价并恢复按钮
const reqBeforeRetry = requests.length;
win.PourOpsPosLoyalty.refresh();
await waitForRequests(reqBeforeRetry + 1);
requests[requests.length - 1].reject(new TypeError('network down'));
await new Promise(r => setTimeout(r, 10));
assert.equal(previewErr.hidden, false);
assert.match(previewErr.textContent, /算价请求失败/);
const retryBtn = previewErr.querySelector('[data-retry-preview]');
assert.ok(retryBtn, 'preview failure must render clickable 重试算价 button');
assert.equal(retryBtn.textContent, '重试算价');
retryBtn.click();
await waitForRequests(reqBeforeRetry + 2);
requests[requests.length - 1].resolve(mkJSONResp(true, {
  pricing: { amount_cents: 4500, gross_cents: 4500, discount_cents: 0, external_paid_cents: 4500 },
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(previewErr.hidden, true);
assert.equal(payBtn.disabled, false);
assert.equal(selTotal.textContent, '¥ 45');

// 14. runPreview 收到 data.member == null 时清空过期 currentMember
assert.equal(win.PourOpsPosLoyalty.getMember().id, 9);
assert.equal(balanceMethod.disabled, false);
const reqBeforeNullMember = requests.length;
win.PourOpsPosLoyalty.refresh();
await waitForRequests(reqBeforeNullMember + 1);
requests[requests.length - 1].resolve(mkJSONResp(true, {
  pricing: { amount_cents: 4500, gross_cents: 4500, discount_cents: 0, external_paid_cents: 4500 },
  member: null,
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(win.PourOpsPosLoyalty.getMember(), null, 'data.member === null must clear stale currentMember');
assert.equal(memberIdInput.value, '');
assert.equal(balanceMethod.disabled, true);
assert.equal(usePassCheck.checked, false);

// 重新绑定会员 #9 供弹框测试使用
const reqBeforeRebind = requests.length;
win.PourOpsPosLoyalty.refresh();
await waitForRequests(reqBeforeRebind + 1);
requests[requests.length - 1].resolve(mkJSONResp(true, {
  pricing: { amount_cents: 4500, gross_cents: 4500, discount_cents: 0, external_paid_cents: 4500 },
  member: { id: 9, name: '测试会员', phone: '138****8000', balance_cents: 5000, points: 10 },
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(win.PourOpsPosLoyalty.getMember().id, 9);

// 15. openModal('quick') 清空残留姓名/手机 + 弹框在途禁关闭 + 失败重开复用 idempotency_key
modalNameInput.value = '残留客户';
modalPhoneInput.value = '13900001111';
openQuickModalBtn.click();
assert.equal(modalNameInput.value, '', 'openModal(quick) must clear residual name');
assert.equal(modalPhoneInput.value, '', 'openModal(quick) must clear residual phone');
closeModalBtn.click();

openRechargeModalBtn.click();
assert.equal(modal.attrs.open, '');
const firstIdemKey = modalIdemInput.value;
assert.ok(firstIdemKey, 'modal must generate an idempotency_key');
payAmtInput.value = '300';
bonusAmtInput.value = '20';

const reqBeforeModal = requests.length;
modalForm.dispatch('submit');
await waitForRequests(reqBeforeModal + 1);
const modalReq1 = requests[requests.length - 1];
assert.equal(modalSubmitBtn.disabled, true, 'submit button must be disabled while modal request is in flight');
assert.equal(closeModalBtn.disabled, true, 'close button must be disabled while modal request is in flight');
closeModalBtn.click();
assert.equal(modal.attrs.open, '', 'clicking close while in-flight must not close modal');
const cancelEv = modal.dispatch('cancel');
assert.equal(cancelEv.defaultPrevented, true, 'Escape/cancel event while in-flight must be prevented');

// 模拟网络失败 -> 解锁 -> 关闭再重开 -> 必须复用同一 idempotency_key
modalReq1.reject(new TypeError('network reset'));
await new Promise(r => setTimeout(r, 10));
assert.equal(modalSubmitBtn.disabled, false);
assert.equal(closeModalBtn.disabled, false);
assert.equal(modalErr.hidden, false);
closeModalBtn.click();
assert.equal(modal.attrs.open, undefined, 'modal should close after request settles');

openRechargeModalBtn.click();
assert.equal(modalIdemInput.value, firstIdemKey, 'reopening failed recharge draft must reuse idempotency_key');
payAmtInput.value = '300';
modalForm.dispatch('submit');
await waitForRequests(reqBeforeModal + 2);
const modalReq2 = requests[requests.length - 1];
assert.match(modalReq2.body, new RegExp(`idempotency_key=${firstIdemKey}`), 'retried submit must reuse exact idempotency_key');
modalReq2.resolve(mkJSONResp(true, {
  member: { id: 9, name: '测试会员', phone: '138****8000', balance_cents: 37000, points: 10 },
}));
await new Promise(r => setTimeout(r, 10));
assert.equal(modal.attrs.open, undefined, 'successful submit must close modal');
// 吸收成功后的自动 preview
await waitForRequests(reqBeforeModal + 3);
requests[requests.length - 1].resolve(mkJSONResp(true, {
  pricing: { amount_cents: 4500, gross_cents: 4500, discount_cents: 0, external_paid_cents: 4500 },
}));
await new Promise(r => setTimeout(r, 10));

// 成功后再次打开充值弹框，必须生成全新 idempotency_key
openRechargeModalBtn.click();
assert.notEqual(modalIdemInput.value, firstIdemKey, 'new draft after success must get a fresh idempotency_key');

// 16. AbortController 超时回归：读接口 8s / 写接口 15s 超时中断并提示
{
  const tById = new Map();
  const tmk = (tag, id) => {
    const n = new FakeNode(tag, id);
    if (id) tById.set(id, n);
    return n;
  };
  const tSide = tmk('aside');
  tSide.dataset.orderId = '99';
  const tForm = tmk('form', 'pay-form');
  const tItem = tmk('input');
  tItem.value = '201';
  tItem.checked = true;
  tForm.checkedItems = [tItem];
  const tQr = tmk('input');
  tQr.value = 'qr';
  tQr.checked = true;
  tForm.methods = [tQr];
  tmk('strong', 'sel-total');
  tmk('span', 'sel-gross');
  tmk('input', 'expected-total-cents');
  tmk('input', 'expected-external-cents');
  const tPayBtn = tmk('button', 'pay-btn');
  tmk('div', 'preview-badges');
  const tPrevErr = tmk('p', 'preview-err');
  tPrevErr.hidden = true;
  const tMemberErr = tmk('p', 'member-bar-err');
  tMemberErr.hidden = true;
  tmk('input', 'member-id-input');
  const tSearchInput = tmk('input', 'member-search-input');
  const tSearchMenu = tmk('div', 'member-search-results');
  tSearchMenu.hidden = true;
  const tUnbind = tmk('button', 'member-unbind-btn');
  const tModal = tmk('dialog', 'member-modal');
  const tModalForm = tmk('form', 'member-modal-form');
  const tModalErr = tmk('p', 'member-modal-err');
  tModalErr.hidden = true;
  const tModalMode = tmk('input', 'modal-mode-input');
  tModalMode.value = 'quick';
  const tModalIdem = tmk('input', 'modal-idem-input');
  tModalIdem.value = 'idem-timeout-1';
  const tModalSubmit = tmk('button', 'member-modal-submit');

  let nextTimerId = 1;
  const timers = new Map();
  const fakeSetTimeout = (fn, ms = 0) => {
    const id = nextTimerId++;
    timers.set(id, { fn, ms });
    return id;
  };
  const fakeClearTimeout = id => timers.delete(id);
  const fireTimersByMs = ms => {
    for (const [id, t] of Array.from(timers.entries())) {
      if (t.ms === ms) {
        timers.delete(id);
        t.fn();
      }
    }
  };

  const tReqs = [];
  const abortAwareFetch = (url, opts) => new Promise((resolve, reject) => {
    const req = { url, signal: opts && opts.signal, resolve, reject };
    tReqs.push(req);
    if (req.signal) {
      req.signal.addEventListener('abort', () => {
        const err = new Error('The operation was aborted');
        err.name = 'AbortError';
        reject(err);
      }, { once: true });
    }
  });

  const tWin = { PourOpsPosLoyalty: null };
  const tDoc = {
    readyState: 'complete',
    getElementById: id => tById.get(id) || null,
    querySelector: sel => (sel === '.side[data-order-id]' ? tSide : null),
    querySelectorAll: () => [],
    createElement: tag => new FakeNode(tag),
    addEventListener: () => {},
  };

  vm.runInNewContext(scriptSrc, {
    window: tWin,
    document: tDoc,
    fetch: abortAwareFetch,
    AbortController,
    FormData: class { get() { return ''; } },
    URLSearchParams,
    setTimeout: fakeSetTimeout,
    clearTimeout: fakeClearTimeout,
  });

  // 触发 schedulePreview(0) 的 0ms 定时器 -> 发起 /preview 并挂 8000ms 超时
  fireTimersByMs(0);
  assert.equal(tReqs.length, 1);
  assert.match(tReqs[0].url, /\/preview$/);
  assert.ok(Array.from(timers.values()).some(t => t.ms === 8000), '/preview must register 8000ms read timeout');
  fireTimersByMs(8000);
  await new Promise(r => setTimeout(r, 10));
  assert.equal(tReqs[0].signal.aborted, true);
  assert.equal(tPrevErr.hidden, false);
  assert.match(tPrevErr.textContent, /算价请求超时/);
  assert.ok(tPrevErr.querySelector('[data-retry-preview]'), 'preview timeout must render 重试算价 button');
  assert.equal(tPayBtn.disabled, true);

  // /members/search 挂 8000ms 读超时
  tSearchInput.value = '1380';
  tSearchInput.dispatch('input');
  fireTimersByMs(180);
  assert.equal(tReqs.length, 2);
  assert.match(tReqs[1].url, /\/pos\/members\/search/);
  assert.ok(Array.from(timers.values()).some(t => t.ms === 8000), '/members/search must register 8000ms read timeout');
  fireTimersByMs(8000);
  await new Promise(r => setTimeout(r, 10));
  assert.equal(tReqs[1].signal.aborted, true);
  assert.match(tSearchMenu.textContent, /检索会员超时/);

  // /member 挂 15000ms 写超时
  tUnbind.click();
  assert.equal(tReqs.length, 3);
  assert.match(tReqs[2].url, /\/member$/);
  assert.ok(Array.from(timers.values()).some(t => t.ms === 15000), '/member must register 15000ms write timeout');
  fireTimersByMs(15000);
  await new Promise(r => setTimeout(r, 10));
  assert.equal(tReqs[2].signal.aborted, true);
  assert.equal(tMemberErr.hidden, false);
  assert.match(tMemberErr.textContent, /绑定会员超时/);

  // 弹框写提交挂 15000ms 写超时，超时后保留 idempotency_key 并提示
  tModalForm.dispatch('submit');
  assert.equal(tReqs.length, 4);
  assert.match(tReqs[3].url, /\/pos\/members\/quick$/);
  assert.ok(Array.from(timers.values()).some(t => t.ms === 15000), 'modal write must register 15000ms write timeout');
  fireTimersByMs(15000);
  await new Promise(r => setTimeout(r, 10));
  assert.equal(tReqs[3].signal.aborted, true);
  assert.equal(tModalErr.hidden, false);
  assert.match(tModalErr.textContent, /提交超时/);
  assert.equal(tModalSubmit.disabled, false);
  assert.equal(tModalIdem.value, 'idem-timeout-1');
  assert.ok(tModal);
}

console.log('pos_loyalty_test.mjs passed');
