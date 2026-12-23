(() => {
  const root = document.documentElement;
  const themeButton = document.querySelector('.theme-toggle');
  const syncTheme = () => {
    const dark = root.dataset.theme === 'dark';
    themeButton?.setAttribute('aria-pressed', String(dark));
    const icon = themeButton?.querySelector('i');
    if (icon) icon.className = `bi bi-${dark ? 'sun' : 'moon'}`;
  };
  syncTheme();
  themeButton?.addEventListener('click', () => {
    root.dataset.theme = root.dataset.theme === 'dark' ? 'light' : 'dark';
    try { localStorage.setItem('pourops-theme', root.dataset.theme); } catch (_) {}
    syncTheme();
    document.dispatchEvent(new Event('pourops:theme-change'));
  });

  document.querySelector('.sidebar-link.active')?.setAttribute('aria-current', 'page');

  const sidebar = document.querySelector('.app-sidebar');
  const toggle = document.querySelector('.mobile-menu-toggle');
  const backdrop = document.querySelector('.sidebar-backdrop');
  const workspace = document.querySelector('.app-workspace');
  const mobile = window.matchMedia('(max-width: 991px)');
  let returnFocus = null;

  function setMenu(open) {
    document.body.classList.toggle('menu-open', open);
    toggle?.setAttribute('aria-expanded', String(open));
    if (backdrop) backdrop.hidden = !open;
    if (sidebar) sidebar.inert = mobile.matches && !open;
    if (workspace) workspace.inert = mobile.matches && open;
    if (open) {
      returnFocus = document.activeElement;
      sidebar?.querySelector('a')?.focus();
    } else if (returnFocus) {
      returnFocus.focus();
      returnFocus = null;
    }
  }
  setMenu(false);
  toggle?.addEventListener('click', () => setMenu(!document.body.classList.contains('menu-open')));
  backdrop?.addEventListener('click', () => setMenu(false));
  sidebar?.addEventListener('click', event => {
    if (event.target.closest('a') && mobile.matches) setMenu(false);
  });
  mobile.addEventListener('change', () => setMenu(false));

  document.addEventListener('keydown', event => {
    if (event.key === 'Escape' && document.body.classList.contains('menu-open')) {
      setMenu(false);
    }
    if (event.key === 'Tab' && document.body.classList.contains('menu-open') && sidebar) {
      const links = [...sidebar.querySelectorAll('a, button')];
      if (!links.length) return;
      const first = links[0];
      const last = links[links.length - 1];
      if (event.shiftKey && document.activeElement === first) {
        event.preventDefault();
        last.focus();
      } else if (!event.shiftKey && document.activeElement === last) {
        event.preventDefault();
        first.focus();
      }
    }
  });

  // 统一委托 data-confirm 表单二次确认（捕获阶段先于防重复提交锁执行，取消时直接阻止提交）。
  document.addEventListener('submit', event => {
    const form = event.target;
    if (!form || typeof form.getAttribute !== 'function') return;
    const msg = form.getAttribute('data-confirm');
    if (msg && !window.confirm(msg)) {
      event.preventDefault();
    }
  }, true);

  const submitUnlockTimers = new WeakMap();
  const clearUnlockTimer = form => {
    const tid = submitUnlockTimers.get(form);
    if (tid != null) {
      if (typeof window.clearTimeout === 'function') window.clearTimeout(tid);
      submitUnlockTimers.delete(form);
    }
  };
  const unlockForm = form => {
    clearUnlockTimer(form);
    delete form.dataset.submitting;
    form.removeAttribute('aria-busy');
    form.querySelectorAll('button[type="submit"], button:not([type]), input[type="submit"]').forEach(btn => {
      btn.disabled = false;
    });
  };
  const unlockSubmittingForms = () => {
    document.querySelectorAll('form[data-submitting]').forEach(unlockForm);
  };
  window.addEventListener('pageshow', unlockSubmittingForms);

  document.querySelectorAll('form').forEach(form => {
    form.addEventListener('submit', event => {
      // 行内 onsubmit 或 data-confirm 取消时先于本监听器调用 preventDefault，
      // 不早退就会把按钮永久禁用。
      if (event.defaultPrevented) return;
      if (!form.noValidate && !form.checkValidity()) {
        event.preventDefault();
        form.reportValidity();
        form.classList.add('was-validated');
        return;
      }
      form.classList.add('was-validated');
      if ((form.method || '').toLowerCase() !== 'post' || form.hasAttribute('data-allow-multi')) {
        return;
      }
      if (form.dataset.submitting === '1') {
        event.preventDefault();
        return;
      }
      form.dataset.submitting = '1';
      form.setAttribute('aria-busy', 'true');
      window.setTimeout(() => {
        if (form.dataset.submitting !== '1') return;
        form.querySelectorAll('button[type="submit"], button:not([type]), input[type="submit"]').forEach(btn => {
          btn.disabled = true;
        });
      }, 0);
      clearUnlockTimer(form);
      const unlockId = window.setTimeout(() => {
        if (form.dataset.submitting === '1') unlockForm(form);
      }, 10000);
      submitUnlockTimers.set(form, unlockId);
    });
  });

  document.querySelectorAll('input[type="search"]').forEach(input => {
    if (input.closest('.po-search')) return;
    const wrap = document.createElement('div');
    wrap.className = 'po-search';
    const icon = document.createElement('i');
    icon.className = 'po-search__icon bi bi-search';
    icon.setAttribute('aria-hidden', 'true');
    const clear = document.createElement('button');
    clear.type = 'button';
    clear.className = 'po-search__clear';
    clear.setAttribute('aria-label', '清空搜索');
    clear.innerHTML = '<i class="bi bi-x" aria-hidden="true"></i>';
    if (!input.getAttribute('aria-label') && !input.labels?.length) {
      input.setAttribute('aria-label', input.placeholder || '搜索');
    }
    input.style.width = '';
    input.before(wrap);
    wrap.append(icon, input, clear);
    input.classList.add('po-search__input');

    const sync = () => {
      clear.hidden = !input.value || input.disabled || input.readOnly;
    };
    input.addEventListener('input', sync);
    input.addEventListener('change', sync);
    input.form?.addEventListener('reset', () => setTimeout(sync));
    clear.addEventListener('click', () => {
      input.value = '';
      sync();
      input.dispatchEvent(new Event('input', { bubbles: true }));
      input.dispatchEvent(new Event('change', { bubbles: true }));
      input.focus();
    });
    sync();
  });
})();
