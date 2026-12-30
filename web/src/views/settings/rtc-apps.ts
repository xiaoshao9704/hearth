import { ApiError, createRtcApp, listRtcApps, revokeRtcApp, rotateRtcApp } from '../../api';
import type { NewRtcApp, RtcApp } from '../../api';
import { confirmDialog, esc, icon, toast } from '../../ui';

const sources = new Map([
  ['microphone', '麦克风'],
  ['camera', '摄像头'],
  ['screen_share', '屏幕共享'],
]);
const describe = (app: NewRtcApp | RtcApp) =>
  `最多 ${app.max_participants} 人 · ${app.sources.map((s) => sources.get(s) ?? s).join('、')}`;

// 切页再回来时先等上次写请求结束，再查列表。这个 Promise 不传递密码。
let pending: Promise<void> | undefined;

export function renderRtcApps(body: HTMLElement) {
  let disposed = false;
  body.innerHTML = `
    <div class="pane-col pane-wide rtc-apps">
      <div class="hint-card">
        ${icon('key', 17, 'var(--ember)')}
        <div>凭据允许应用在指定命名空间内接入实时音视频。每个应用单独授权，只勾选必要的媒体来源，并尽量缩短有效期。</div>
      </div>
      <div class="rtc-content"></div>
      <div role="alert" hidden></div>
      <dialog class="dialog" aria-labelledby="rtc-issued" aria-describedby="rtc-warning">
        <div class="dialog-box">
          <div class="dialog-title" id="rtc-issued"></div>
          <div class="dialog-body" id="rtc-warning">密码只显示这一次。请保存在应用服务端，勿发给他人或写入客户端。关闭后如有遗失，需轮换密码。</div>
          <code class="mono" tabindex="0"></code>
          <div role="status"></div>
          <div class="dialog-actions">
            <button class="hit btn" type="button" data-close>关闭</button>
            <button class="hit btn btn-primary" type="button" data-copy>${icon('copy', 14)} 复制密码</button>
          </div>
        </div>
      </dialog>
    </div>`;
  const content = body.querySelector<HTMLElement>('.rtc-content')!;
  const error = body.querySelector<HTMLElement>('[role=alert]')!;
  const dialog = body.querySelector('dialog')!;
  const secret = dialog.querySelector('code')!;
  const status = dialog.querySelector<HTMLElement>('[role=status]')!;

  function clearSecret() {
    secret.textContent = '';
    status.textContent = '';
    dialog.close();
  }
  dialog.querySelector('[data-close]')!.addEventListener('click', clearSecret);
  dialog.addEventListener('cancel', clearSecret);
  dialog.addEventListener('close', () => {
    clearSecret();
    if (!disposed) content.querySelector('button')?.focus();
  });
  window.addEventListener('pagehide', clearSecret);
  dialog.querySelector('[data-copy]')!.addEventListener('click', async () => {
    if (!secret.textContent) return;
    try {
      await navigator.clipboard.writeText(secret.textContent);
      if (dialog.open) status.textContent = '密码已复制';
    } catch {
      if (dialog.open) {
        secret.focus();
        window.getSelection()?.selectAllChildren(secret);
        status.textContent = '复制失败，请手动复制上方密码';
      }
    }
  });

  function message(text: string) {
    error.hidden = !text;
    error.textContent = text;
    if (text) error.scrollIntoView({ block: 'nearest' });
  }

  function needsRefresh(text: string) {
    content.innerHTML = '<button type="button" class="hit btn">刷新列表</button>';
    content.querySelector('button')!.onclick = load;
    message(text);
  }

  async function load() {
    message('');
    content.innerHTML = '<div role="status">正在加载应用凭据…</div>';
    try {
      if (pending) await pending;
      if (disposed) return;
      const { apps } = await listRtcApps();
      if (disposed) return;
      content.innerHTML = `
        <div class="list-box">
          <div class="list-row">
            <strong>我的应用 · ${apps.length}</strong>
            <button type="button" class="hit btn btn-primary" data-new>创建凭据</button>
          </div>
          ${apps.length ? apps.map(row).join('') : '<div class="table-empty">还没有应用凭据</div>'}
        </div>`;
      content.querySelector<HTMLButtonElement>('[data-new]')!.onclick = showForm;
      content.querySelectorAll('article').forEach((item, i) => {
        const app = apps[i];
        const label = `「${app.name}」（${app.namespace}）`;
        item.querySelector<HTMLButtonElement>('[data-rotate]')!.onclick = () =>
          confirmWrite('轮换', `轮换${label}的密码后，旧密码立即失效。请及时更新应用配置。新密码只显示一次。`,
            () => rotateRtcApp(app.id));
        item.querySelector<HTMLButtonElement>('[data-revoke]')!.onclick = () =>
          confirmWrite('撤销', `撤销${label}的凭据后，应用将无法再用它接入。此操作不可恢复。`,
            () => revokeRtcApp(app.id));
      });
    } catch (e) {
      if (!disposed) needsRefresh(e instanceof ApiError ? e.message : '无法读取应用凭据，请刷新列表');
    }
  }

  function row(app: RtcApp) {
    const expired = app.expires_at <= Date.now();
    return `
      <article class="list-row" aria-label="${esc(app.name)}">
        <div class="rtc-meta">
          <strong>${esc(app.name)}</strong>
          ${expired ? '<span class="chip tag-red">已过期</span>' : ''}
          <div>命名空间 <span class="mono">${esc(app.namespace)}</span></div>
          <div>${esc(describe(app))}</div>
          <div>到期时间 ${esc(new Date(app.expires_at).toLocaleString())}</div>
        </div>
        <div class="rtc-actions">
          <button type="button" class="hit btn btn-sm" data-rotate>轮换密码</button>
          <button type="button" class="hit btn btn-sm btn-danger" data-revoke>撤销</button>
        </div>
      </article>`;
  }

  function showForm() {
    message('');
    content.innerHTML = `
      <form class="card pane-col" autocomplete="off">
        <strong>创建应用凭据</strong>
        <div class="rtc-fields">
          <label>应用名称<span class="field"><input name="name" required pattern=".*\\S.*" /></span></label>
          <label>命名空间<span class="field"><input name="namespace" required pattern="[a-z0-9\\-]{3,32}"
            autocapitalize="none" spellcheck="false" aria-describedby="rtc-format" /></span>
            <small id="rtc-format">3–32 位小写字母、数字或短横线</small>
          </label>
          <label>人数上限（2–16 人）<span class="field"><input name="max_participants" type="number" inputmode="numeric" min="2" max="16" required value="2" /></span></label>
          <label>有效期（1–365 天）<span class="field"><input name="expires_in_days" type="number" inputmode="numeric" min="1" max="365" required value="7" /></span></label>
        </div>
        <fieldset>
          <legend>允许发布的媒体来源（至少一项）</legend>
          <div class="rtc-actions">${Array.from(sources, ([source, label]) =>
            `<label><input name="sources" type="checkbox" value="${source}" ${source === 'microphone' ? 'checked' : ''} />${label}</label>`,
          ).join('')}</div>
        </fieldset>
        <div class="rtc-actions">
          <button type="button" class="hit btn">取消</button>
          <button type="submit" class="hit btn btn-primary">创建凭据</button>
        </div>
      </form>`;
    const form = content.querySelector('form')!;
    form.querySelector('input')!.focus();
    form.querySelector('button')!.onclick = load;
    form.onsubmit = (ev) => {
      ev.preventDefault();
      const data = new FormData(form);
      const app: NewRtcApp = {
        name: String(data.get('name')).trim(),
        namespace: String(data.get('namespace')),
        max_participants: Number(data.get('max_participants')),
        sources: data.getAll('sources').map(String),
        expires_in_days: Number(data.get('expires_in_days')),
      };
      if (!app.sources.length) {
        message('请至少选择一项媒体来源');
        form.querySelector<HTMLInputElement>('[name=sources]')!.focus();
        return;
      }
      void confirmWrite('创建', `授权「${app.name}」使用命名空间 ${app.namespace}，${describe(app)}，有效期 ${app.expires_in_days} 天。密码只显示一次。`,
        () => createRtcApp(app));
    };
  }

  async function confirmWrite(
    action: '创建' | '轮换' | '撤销',
    detail: string,
    write: () => Promise<{ app: RtcApp; token: string } | void>,
  ) {
    if (pending || disposed) return;
    const ok = await confirmDialog({
      title: `确认${action}应用凭据？`, body: detail, danger: action !== '创建', confirmText: `确认${action}`,
    });
    if (!ok || disposed || pending) return;
    message('');
    content.inert = true;
    content.setAttribute('aria-busy', 'true');
    pending = write().then((result) => {
      if (disposed) return;
      if (action === '撤销') {
        toast('应用凭据已撤销', 'ok');
      } else {
        if (!result?.app?.id || typeof result.token !== 'string' || !result.token) throw new Error();
        dialog.querySelector('.dialog-title')!.textContent = `「${result.app.name}」的新密码`;
        dialog.showModal();
        secret.textContent = result.token;
      }
      void load();
    }).catch((e) => {
      if (disposed) return;
      if (e instanceof ApiError && e.status >= 400 && e.status < 500 && e.status !== 408) {
        message(e.message);
      } else {
        const recovery = action === '撤销' ? '' : '若未取得密码，请对已有凭据轮换密码。';
        needsRefresh(`${action}结果未知，请先刷新列表核对，勿重复提交。${recovery}`);
      }
    }).finally(() => {
      pending = undefined;
      content.inert = false;
      content.removeAttribute('aria-busy');
    });
  }

  void load();
  return () => {
    disposed = true;
    window.removeEventListener('pagehide', clearSecret);
    clearSecret();
  };
}
