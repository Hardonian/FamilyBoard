// FamilyBoard First-Run Onboarding & Everyday Polish (Zero Dependencies)
(function() {
  'use strict';

  const DEFAULT_SECTIONS = { timeline: true, triage: true, dinner: true, chores: true };
  let obStep = 1;
  let obColor = '#4f46e5';
  let obMembers = [];
  let quickKind = 'task';

  function getStore(k) { try { return localStorage.getItem(k); } catch (_) { return null; } }
  function setStore(k, v) { try { localStorage.setItem(k, v); } catch (_) {} }
  function api() { return window.FamilyBoardKiosk || null; }

  function getVisibleSections() {
    try {
      const parsed = JSON.parse(getStore('fb_visible_sections') || 'null');
      return parsed && typeof parsed === 'object' ? Object.assign({}, DEFAULT_SECTIONS, parsed) : Object.assign({}, DEFAULT_SECTIONS);
    } catch (_) {
      return Object.assign({}, DEFAULT_SECTIONS);
    }
  }

  function applyVisibleSections(sections) {
    const map = sections || getVisibleSections();
    document.querySelectorAll('[data-board-section]').forEach((el) => {
      const key = el.dataset.boardSection;
      if (key in map) el.classList.toggle('hidden', !map[key]);
    });
  }

  // --- 60-Second 3-Step First-Run Onboarding ---
  function setupOnboarding() {
    const modal = document.getElementById('onboarding-modal');
    if (!modal) return;

    const btnSkip = document.getElementById('btn-ob-skip');
    const btnBack = document.getElementById('btn-ob-back');
    const btnNext = document.getElementById('btn-ob-next');
    const btnAddMember = document.getElementById('btn-ob-add-member');
    const inputMember = document.getElementById('ob-member-name');
    const inputHouse = document.getElementById('ob-household-name');
    const btnStartFresh = document.getElementById('btn-ob-start-fresh');
    const btnExploreSample = document.getElementById('btn-ob-explore-sample');

    const savedName = getStore('fb_household_name');
    if (savedName && inputHouse) inputHouse.value = savedName;

    try {
      const savedMembers = JSON.parse(getStore('fb_custom_members') || '[]');
      if (Array.isArray(savedMembers)) obMembers = savedMembers;
    } catch (_) {}

    const savedSections = getVisibleSections();
    document.querySelectorAll('[data-ob-section]').forEach((cb) => {
      cb.checked = Boolean(savedSections[cb.dataset.obSection]);
    });

    document.querySelectorAll('#ob-color-row .ob-color-dot').forEach((dot) => {
      dot.addEventListener('click', () => {
        obColor = dot.dataset.color || '#4f46e5';
        document.querySelectorAll('#ob-color-row .ob-color-dot').forEach((d) => {
          const active = d === dot;
          d.classList.toggle('selected', active);
          d.setAttribute('aria-checked', String(active));
        });
      });
    });

    function addMember() {
      const name = (inputMember?.value || '').trim();
      if (!name) return;
      obMembers.push({
        id: 'member-' + Date.now() + '-' + obMembers.length,
        name: name,
        display_color: obColor,
        writable: false,
        provider: 'local'
      });
      if (inputMember) { inputMember.value = ''; inputMember.focus(); }
      renderMembers();
    }

    function renderMembers() {
      const list = document.getElementById('ob-members-list');
      if (!list) return;
      const frag = document.createDocumentFragment();
      obMembers.forEach((m, idx) => {
        const chip = document.createElement('span');
        chip.className = 'ob-member-chip';
        const dot = document.createElement('span');
        dot.className = 'member-avatar-dot';
        dot.style.backgroundColor = m.display_color || '#4f46e5';
        dot.textContent = (m.name || '?').charAt(0).toUpperCase();
        const label = document.createElement('span');
        label.textContent = m.name;
        const rm = document.createElement('button');
        rm.type = 'button';
        rm.className = 'ob-member-rm';
        rm.setAttribute('aria-label', 'Remove ' + m.name);
        rm.textContent = '×';
        rm.addEventListener('click', () => { obMembers.splice(idx, 1); renderMembers(); });
        chip.append(dot, label, rm);
        frag.appendChild(chip);
      });
      list.replaceChildren(frag);
    }

    function setStep(step) {
      obStep = Math.max(1, Math.min(3, step));
      const titles = ['Name your household', 'Choose board sections', 'Ready when you are'];
      const label = document.getElementById('ob-step-label');
      const title = document.getElementById('ob-title');
      if (label) label.textContent = `Step ${obStep} of 3 · Welcome to FamilyBoard`;
      if (title) title.textContent = titles[obStep - 1];

      modal.querySelectorAll('.ob-step').forEach((s) => {
        s.classList.toggle('hidden', Number(s.dataset.obStep) !== obStep);
      });
      modal.querySelectorAll('.ob-dot').forEach((d) => {
        d.classList.toggle('active', Number(d.dataset.obDot) <= obStep);
      });
      if (btnBack) btnBack.classList.toggle('hidden', obStep === 1);
      if (btnNext) btnNext.classList.toggle('hidden', obStep === 3);
    }

    function persistSettings() {
      const houseName = (inputHouse?.value || '').trim();
      if (houseName) setStore('fb_household_name', houseName);
      setStore('fb_custom_members', JSON.stringify(obMembers));
      const sections = Object.assign({}, DEFAULT_SECTIONS);
      document.querySelectorAll('[data-ob-section]').forEach((cb) => {
        sections[cb.dataset.obSection] = Boolean(cb.checked);
      });
      setStore('fb_visible_sections', JSON.stringify(sections));
      applyVisibleSections(sections);
      const k = api();
      if (k) {
        k.updateClock();
        k.renderMemberFilterStrip();
      }
    }

    function closeOnboarding(markDone) {
      if (markDone) setStore('fb_onboarding_complete', 'true');
      modal.classList.add('hidden');
      modal.style.display = 'none';
      modal.setAttribute('aria-hidden', 'true');
    }

    function openOnboarding() {
      renderMembers();
      setStep(1);
      modal.classList.remove('hidden');
      modal.style.display = 'flex';
      modal.setAttribute('aria-hidden', 'false');
      if (inputHouse) inputHouse.focus();
    }

    btnAddMember?.addEventListener('click', addMember);
    inputMember?.addEventListener('keydown', (e) => {
      if (e.key === 'Enter') { e.preventDefault(); addMember(); }
    });
    btnSkip?.addEventListener('click', () => { persistSettings(); closeOnboarding(true); });
    btnBack?.addEventListener('click', () => setStep(obStep - 1));
    btnNext?.addEventListener('click', () => { persistSettings(); setStep(obStep + 1); });

    btnStartFresh?.addEventListener('click', () => {
      persistSettings();
      closeOnboarding(true);
      const k = api();
      if (k) {
        k.setDemoMode(false, false);
        k.renderView();
        k.showToast('Household ready ✓', false);
      }
    });

    btnExploreSample?.addEventListener('click', () => {
      persistSettings();
      closeOnboarding(true);
      const k = api();
      if (k) {
        k.setDemoMode(true, true);
      }
    });

    modal.addEventListener('click', (e) => {
      if (e.target === modal) { persistSettings(); closeOnboarding(true); }
    });

    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape' && modal.getAttribute('aria-hidden') === 'false') {
        e.preventDefault();
        persistSettings();
        closeOnboarding(true);
      } else if (e.key === 'Escape' && document.body.classList.contains('wall-mode')) {
        const k = api();
        if (k) k.applyWallMode(false, true);
      }
    });

    // Only auto-open on genuinely empty/fresh households or explicit ?onboarding=1
    const params = new URLSearchParams(window.location.search);
    if (params.get('onboarding') === '1') {
      setTimeout(openOnboarding, 150);
    } else if (getStore('fb_onboarding_complete') !== 'true') {
      setTimeout(() => {
        const k = api();
        if (!k) return;
        const st = k.getState();
        if (!st.demoMode && (!st.cachedEvents || st.cachedEvents.length === 0) && (!st.pendingCandidates || st.pendingCandidates.length === 0)) {
          openOnboarding();
        }
      }, 750);
    }
  }

  // --- Fast Single-Input Quick-Add Bar ---
  function setupQuickAddBar() {
    const form = document.getElementById('quick-add-bar');
    const input = document.getElementById('quick-add-input');
    if (!form || !input) return;

    const placeholders = {
      task: 'Quick add a chore or task… (press Enter)',
      note: 'Quick add a household note or grocery item… (press Enter)',
      reminder: 'Quick add a schedule reminder, e.g. Dentist 3pm… (press Enter)'
    };

    form.querySelectorAll('.quick-kind-btn').forEach((btn) => {
      btn.addEventListener('click', () => {
        quickKind = btn.dataset.quickKind || 'task';
        form.querySelectorAll('.quick-kind-btn').forEach((b) => {
          const active = b === btn;
          b.classList.toggle('active', active);
          b.setAttribute('aria-pressed', String(active));
        });
        input.placeholder = placeholders[quickKind] || placeholders.task;
        input.focus();
      });
    });

    form.addEventListener('submit', async (e) => {
      e.preventDefault();
      const text = input.value.trim();
      if (!text) { input.focus(); return; }
      const k = api();
      if (!k) return;
      const st = k.getState();

      if (st.demoMode && st.demoState) {
        if (quickKind === 'task') {
          const chore = { id: 'demo-chore-' + Date.now(), title: text, owner: 'Home', calendar_id: 'demo-home', done: false };
          st.demoState.chores.push(chore);
          input.value = '';
          k.renderView(true);
          k.showToast('Task added ✓', () => {
            st.demoState.chores = st.demoState.chores.filter(c => c.id !== chore.id);
            k.renderView(true);
            k.showToast('Task removed', false);
          });
        } else {
          const now = new Date();
          const start = new Date(now);
          let end = new Date(now);
          let allDay = quickKind === 'note';
          if (allDay) {
            start.setHours(0, 0, 0, 0);
            end = new Date(start);
            end.setDate(end.getDate() + 1);
          } else {
            start.setMinutes(0, 0, 0);
            start.setHours(start.getHours() + 1);
            end = new Date(start.getTime() + 3600000);
          }
          const ev = {
            id: 'demo-evt-' + Date.now(),
            calendar_id: 'demo-home',
            title: quickKind === 'note' ? 'Note: ' + text : text,
            start_at: start.toISOString(),
            end_at: end.toISOString(),
            all_day: allDay,
            status: 'confirmed'
          };
          st.demoState.events.push(ev);
          input.value = '';
          k.renderView(true);
          k.showToast(quickKind === 'note' ? 'Note added ✓' : 'Reminder added ✓', () => {
            st.demoState.events = st.demoState.events.filter(x => x.id !== ev.id);
            k.renderView(true);
            k.showToast('Item removed', false);
          });
        }
        return;
      }

      // Live mode: create directly via /api/events
      const cals = k.getActiveCalendars();
      const targetCal = cals.find(c => c.writable && c.default_write_target) || cals.find(c => c.writable);
      if (!targetCal) {
        k.showToast('Connect a writable calendar in Admin first', false);
        return;
      }

      let title = quickKind === 'task' ? 'Chore: ' + text : quickKind === 'note' ? 'Note: ' + text : text;
      let startAt = new Date();
      let endAt = new Date();
      let allDay = quickKind !== 'reminder';

      if (allDay) {
        startAt.setHours(0, 0, 0, 0);
        endAt = new Date(startAt);
        endAt.setDate(endAt.getDate() + 1);
      } else {
        try {
          const pResp = await fetch('/api/kiosk/parse-natural', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ text: text })
          });
          if (pResp.ok) {
            const parsed = await pResp.json();
            if (parsed.title) title = parsed.title;
            if (parsed.start_at) startAt = new Date(parsed.start_at);
            if (parsed.end_at) endAt = new Date(parsed.end_at);
            allDay = Boolean(parsed.all_day);
          } else {
            throw new Error('fallback');
          }
        } catch (_) {
          startAt.setMinutes(0, 0, 0);
          startAt.setHours(startAt.getHours() + 1);
          endAt = new Date(startAt.getTime() + 3600000);
        }
      }

      try {
        const resp = await fetch('/api/events', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            calendar_id: targetCal.id,
            title: title,
            start_at: startAt.toISOString(),
            end_at: endAt.toISOString(),
            all_day: allDay
          })
        });
        if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
        const created = await resp.json();
        input.value = '';
        k.renderView();
        const label = quickKind === 'task' ? 'Task added ✓' : quickKind === 'note' ? 'Note added ✓' : 'Reminder added ✓';
        k.showToast(label, async () => {
          if (created && created.id) {
            await fetch(`/api/events/${encodeURIComponent(created.id)}`, { method: 'DELETE' });
            k.renderView();
            k.showToast('Item removed', false);
          }
        });
      } catch (_) {
        k.showToast('Could not save item — please retry', false);
      }
    });
  }

  document.addEventListener('DOMContentLoaded', () => {
    applyVisibleSections();
    setupOnboarding();
    setupQuickAddBar();
  });
})();
