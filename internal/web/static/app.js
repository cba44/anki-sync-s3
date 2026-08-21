// The pages arrive fully rendered; this only keeps the live numbers moving so
// the dashboard does not sit visibly stale while you watch it. Everything here
// is optional — with JavaScript off the page is still correct, just static.

(function () {
  var btn = document.getElementById('theme-btn');
  if (btn) {
    btn.addEventListener('click', function () {
      var light = document.documentElement.getAttribute('data-theme') === 'light';
      document.documentElement.setAttribute('data-theme', light ? 'dark' : 'light');
      localStorage.setItem('theme', light ? 'dark' : 'light');
    });
  }

  var dot = document.getElementById('status-dot');
  if (dot) {
    var PERIOD = 15000;
    var nextAt = Date.now() + PERIOD;
    var countdown = document.getElementById('refresh-in');

    function tick() {
      if (!countdown) return;
      // The poll is skipped while the tab is hidden, so counting down to a
      // refresh that will not happen would be misleading.
      if (document.hidden) { countdown.textContent = 'paused'; return; }
      var left = Math.max(0, Math.ceil((nextAt - Date.now()) / 1000));
      countdown.textContent = left > 0 ? 'refreshing in ' + left + 's' : 'refreshing…';
    }

    async function poll() {
      if (document.hidden) { nextAt = Date.now() + PERIOD; return; }
      try {
        var r = await fetch('/api/stats', { cache: 'no-store' });
        // An expired session redirects to the login page, which is HTML, not
        // JSON — reload so the browser lands on the login form rather than
        // silently showing numbers that stopped updating.
        if (r.redirected || !r.ok) { location.reload(); return; }
        var d = await r.json();
        dot.className = 'dot ' + (d.Up ? 'up' : 'down');
        document.getElementById('status-label').textContent =
          'Sync server ' + (d.Up ? 'running' : 'unreachable');
        document.getElementById('stat-uptime').textContent = d.Uptime;
        document.getElementById('stat-size').textContent = d.TotalSize;
        document.getElementById('stat-backups').textContent = d.Backups ? d.Backups.length : 0;
      } catch (e) { /* keep the last known values */ }
      nextAt = Date.now() + PERIOD;
    }

    setInterval(poll, PERIOD);
    setInterval(tick, 1000);
    // Returning to the tab should not leave a stale "paused" until the next
    // second boundary.
    document.addEventListener('visibilitychange', tick);
    tick();
  }

  var log = document.getElementById('log');
  var filter = document.getElementById('filter');
  if (log && filter) {
    var all = log.textContent.split('\n');
    filter.addEventListener('input', function (e) {
      var q = e.target.value.toLowerCase();
      var lines = q ? all.filter(function (l) { return l.toLowerCase().includes(q); }) : all;
      log.textContent = lines.join('\n');
      document.getElementById('count').textContent =
        q ? lines.length + ' of ' + all.length + ' lines' : '';
    });
    log.scrollTop = log.scrollHeight;
  }
  // Restore and delete ask first. The buttons ship disabled and are enabled
  // here, so a page without JavaScript cannot fire a destructive action with no
  // confirmation — it shows the noscript note instead.
  var dialog = document.getElementById('confirm');
  if (dialog && typeof dialog.showModal === 'function') {
    var title = document.getElementById('confirm-title');
    var name = document.getElementById('confirm-name');
    var body = document.getElementById('confirm-body');
    var go = document.getElementById('confirm-go');
    var offsite = document.getElementById('confirm-offsite');
    var offsiteBox = document.getElementById('confirm-offsite-box');
    var offsiteKey = document.getElementById('confirm-offsite-key');
    var pending = null;

    var buttons = document.querySelectorAll('button[data-confirm]');
    for (var i = 0; i < buttons.length; i++) {
      buttons[i].disabled = false;
      buttons[i].addEventListener('click', function (e) {
        var b = e.currentTarget;
        var form = b.form;
        var subject = b.getAttribute('data-confirm-name');
        // "select" means the name is whatever the dropdown is showing.
        if (subject === 'select' && form) {
          var sel = form.querySelector('select[name="name"]');
          subject = sel ? sel.value : '';
        }
        title.textContent = b.getAttribute('data-confirm-title');
        name.textContent = subject;
        body.textContent = b.getAttribute('data-confirm-body');
        go.textContent = b.getAttribute('data-confirm');

        // Only the delete buttons carry a key, and only when a bucket is
        // configured. The box is cleared on every open: it asks to destroy the
        // last remaining copy, which is not a thing to inherit from whatever
        // was confirmed a moment ago.
        var key = b.getAttribute('data-confirm-offsite');
        if (offsite) {
          offsiteBox.checked = false;
          offsite.hidden = !key;
          if (key) offsiteKey.textContent = key;
        }

        pending = form;
        dialog.showModal();
      });
    }

    // Escape and Cancel both leave returnValue empty, so only "go" acts.
    dialog.addEventListener('close', function () {
      if (dialog.returnValue === 'go' && pending) {
        // The hidden field exists only on the delete form, and only with a
        // bucket configured; the server checks that again before acting on it.
        var field = pending.querySelector('input[name="offsite"]');
        if (field) {
          field.value = offsiteBox && offsiteBox.checked && offsite && !offsite.hidden ? 'on' : '';
        }
        pending.requestSubmit ? pending.requestSubmit() : pending.submit();
      }
      pending = null;
    });
  }
})();