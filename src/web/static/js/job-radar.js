/* Job Radar: instances in the middle, inventories on a ring around them,
   and a link from an instance to an inventory for the jobs that ran there
   in the window. A link thickens and warms with its job count; a running
   job sends dots along it. An instance is coloured by the capacity it has
   used. The snapshot comes from /job_radar/data and is read again when the
   websocket reports a job's status change (and every 20 seconds, for
   capacity that changes without one). */
(function () {
  'use strict';
  var root = document.querySelector('[data-job-radar]');
  if (!root || !window.d3) return;
  var d3 = window.d3;
  var t = window.t || function (s) { return s; };
  var $ = function (s, r) { return (r || document).querySelector(s); };
  var esc = function (s) { return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) { return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]; }); };

  var svg = d3.select($('[data-radar-svg]', root));
  var tooltip = $('[data-radar-tooltip]', root);
  var windowSel = $('[data-radar-window]');
  var idleToggle = $('[data-radar-idle]');
  var groupsToggle = $('[data-radar-groups]');
  var live = $('[data-radar-live]');
  var liveText = $('[data-radar-live-text]');

  var CAPACITY = d3.interpolateRgbBasis(['#3e8635', '#f0ab00', '#c9190b']);
  var HEAT = d3.interpolateRgbBasis(['#73bcf7', '#8476d1', '#ec7a08']);
  var SYMBOL = { control: 'C', execution: 'Ex', hybrid: 'Hy' };
  var INV_PATH = { smart: 'smart_inventory', constructed: 'constructed_inventory' };
  var RUNNING = { running: 1 }, QUEUED = { pending: 1, waiting: 1 }, FAILED = { failed: 1, error: 1 };

  var width = 0, height = 0, ringR = 200;
  var nodes = [], links = [], tetherLinks = [], byKey = {};
  var snapshot = null, prevJobs = null, hovered = null;

  // ------------------------------------------------------------------ scene
  var defs = svg.append('defs');
  var glow = defs.append('filter').attr('id', 'radar-glow').attr('x', '-50%').attr('y', '-50%').attr('width', '200%').attr('height', '200%');
  glow.append('feGaussianBlur').attr('stdDeviation', 6).attr('result', 'b');
  var gm = glow.append('feMerge'); gm.append('feMergeNode').attr('in', 'b'); gm.append('feMergeNode').attr('in', 'SourceGraphic');
  var sweepGrad = defs.append('linearGradient').attr('id', 'radar-sweep').attr('x1', '0').attr('y1', '0').attr('x2', '1').attr('y2', '0');
  sweepGrad.append('stop').attr('offset', '0%').style('stop-color', 'var(--ascender-radar-sweep)').attr('stop-opacity', 0);
  sweepGrad.append('stop').attr('offset', '100%').style('stop-color', 'var(--ascender-radar-sweep)').attr('stop-opacity', 1);

  var viewport = svg.append('g');
  var bg = viewport.append('g');
  var sweep = bg.append('path').attr('fill', 'url(#radar-sweep)');
  var rings = bg.append('g');
  var tetherLayer = viewport.append('g');
  var linkLayer = viewport.append('g');
  var dotLayer = viewport.append('g');
  var fxLayer = viewport.append('g');
  var nodeLayer = viewport.append('g');

  // A zoom or pan of the viewer's own stops the automatic fit until Fit to
  // screen.
  var userZoomed = false, lastFit = null;
  var zoom = d3.zoom().scaleExtent([0.2, 4]).on('zoom', function (e) {
    viewport.attr('transform', e.transform);
    if (e.sourceEvent) userZoomed = true;
  });
  svg.call(zoom).on('dblclick.zoom', null);

  var sim = d3.forceSimulation()
    .force('charge', d3.forceManyBody().strength(function (d) { return d.kind === 'group' ? -900 : d.kind === 'instance' ? (d.parent ? -150 : -600) : -40; }))
    .force('collide', d3.forceCollide().radius(function (d) { return d.r + (d.kind === 'inventory' ? 6 : d.parent ? 14 : 24); }))
    .force('link', d3.forceLink().id(function (d) { return d.key; }).strength(0.6))
    .force('x', d3.forceX(0).strength(function (d) { return d.kind === 'inventory' ? 0 : d.parent ? 0.03 : 0.12; }))
    .force('y', d3.forceY(0).strength(function (d) { return d.kind === 'inventory' ? 0 : d.parent ? 0.03 : 0.12; }))
    .force('contain', contain)
    .alphaDecay(0.03)
    .on('tick', ticked);

  // Instances and groups stay inside the inventory ring.
  function contain() {
    nodes.forEach(function (d) {
      if (d.kind === 'inventory') return;
      var lim = Math.max(40, ringR - 55 - d.r), dist = Math.sqrt(d.x * d.x + d.y * d.y);
      if (dist > lim) { var k = 0.25 * (dist - lim) / dist; d.vx -= d.x * k; d.vy -= d.y * k; }
    });
  }

  function resize() {
    var b = root.getBoundingClientRect();
    width = b.width; height = b.height;
    ringR = Math.max(160, Math.min(width, height) / 2 - 70);
    sim.force('link').distance(function (l) { return l.source.r + l.target.r + 22; });
    placeRing(false);
    autoFitSoon(300);
    var sweepPath = d3.arc()({ innerRadius: 0, outerRadius: ringR + 40, startAngle: 0, endAngle: Math.PI / 3 });
    sweep.attr('d', sweepPath);
    var rs = rings.selectAll('circle').data([0.33, 0.66, 1, 1.15]);
    rs.join('circle').attr('class', 'ascender-radar__ring').attr('r', function (f) { return ringR * f; });
    sim.alpha(Math.max(sim.alpha(), 0.3)).restart();
  }

  // Inventories are not in the physics: each holds its place on the ring.
  // A new one takes the middle of the widest gap, and one that leaves leaves
  // its gap; only when two come too close for their labels does the ring
  // glide back to even spacing. So a job's link or a new inventory moves
  // nothing else.
  var glideTimer = null, TAU = 2 * Math.PI;
  function norm(a) { a %= TAU; return a < 0 ? a + TAU : a; }
  function placeRing(animate) {
    var inv = nodes.filter(function (n) { return n.kind === 'inventory'; });
    if (!inv.length) return;
    inv.forEach(function (n) { n.from = n.to = n.angle; });
    var placed = inv.filter(function (n) { return n.angle != null; });
    // An empty ring: evenly, in name order.
    if (!placed.length) inv.forEach(function (n, i) { n.angle = n.from = n.to = -Math.PI / 2 + i * TAU / inv.length; });
    inv.forEach(function (n) {
      if (n.angle != null) return;
      var angles = placed.map(function (m) { return norm(m.to); }).sort(function (x, y) { return x - y; });
      var a = -Math.PI / 2;
      if (angles.length === 1) a = angles[0] + Math.PI;
      else if (angles.length > 1) {
        var best = -1;
        angles.forEach(function (x, i) {
          var y = i + 1 < angles.length ? angles[i + 1] : angles[0] + TAU;
          if (y - x > best) { best = y - x; a = x + (y - x) / 2; }
        });
      }
      n.angle = n.from = n.to = a;
      placed.push(n);
    });
    // Too close for the labels: even spacing, in the order they stand,
    // turned as little as possible.
    var even = TAU / inv.length;
    var order = inv.slice().sort(function (x, y) { return norm(x.to) - norm(y.to); });
    var crowded = order.length > 1 && order.some(function (n, i) {
      var next = order[(i + 1) % order.length];
      var gap = norm(next.to - n.to) || TAU;
      return gap < Math.min(28 / ringR, 0.6 * even);
    });
    if (crowded) {
      var sx = 0, sy = 0;
      order.forEach(function (n, i) { var off = norm(n.to) - i * even; sx += Math.cos(off); sy += Math.sin(off); });
      var base = Math.atan2(sy, sx);
      order.forEach(function (n, i) {
        var d = base + i * even - n.to;
        d -= TAU * Math.round(d / TAU);
        n.to = n.from + d;
      });
    }
    if (glideTimer) { glideTimer.stop(); glideTimer = null; }
    var set = function (f) {
      inv.forEach(function (n) {
        n.angle = n.from + (n.to - n.from) * f;
        n.x = n.fx = Math.cos(n.angle) * ringR; n.y = n.fy = Math.sin(n.angle) * ringR;
      });
      ticked();
    };
    if (!animate || inv.every(function (n) { return n.from === n.to; })) { set(1); return; }
    glideTimer = d3.timer(function (el) {
      var f = Math.min(1, el / 700);
      set(d3.easeCubicInOut(f));
      if (f === 1) { glideTimer.stop(); glideTimer = null; }
    });
  }

  // The view takes in the ring, the inventories' labels and the hubs.
  function fitTransform() {
    if (!nodes.length || !width) return null;
    var e = ringR + 20, x0 = -e, x1 = e, y0 = -e, y1 = e;
    nodes.forEach(function (d) {
      var xs, ys;
      if (d.kind === 'inventory') {
        var out = ringR + d.r + 8 + (d.labelW || 0);
        xs = [d.x, Math.cos(d.angle) * out]; ys = [d.y, Math.sin(d.angle) * out];
      } else {
        var half = Math.max(d.r, (d.labelW || 0) / 2);
        xs = [d.x - half, d.x + half]; ys = [d.y - d.r, d.y + d.r + (d.parent ? 22 : 28)];
      }
      x0 = Math.min(x0, xs[0], xs[1]); x1 = Math.max(x1, xs[0], xs[1]);
      y0 = Math.min(y0, ys[0], ys[1]); y1 = Math.max(y1, ys[0], ys[1]);
    });
    var k = Math.min(2, 0.94 * Math.min(width / (x1 - x0), height / (y1 - y0)));
    return d3.zoomIdentity.translate(width / 2, height / 2).scale(k).translate(-(x0 + x1) / 2, -(y0 + y1) / 2);
  }
  function fit(animate) {
    var tr = fitTransform(); if (!tr) return;
    userZoomed = false; lastFit = tr;
    (animate ? svg.transition().duration(600) : svg).call(zoom.transform, tr);
  }
  // After a change, fit again if the fit has moved enough to notice.
  var fitTimer = null;
  function autoFitSoon(wait) { clearTimeout(fitTimer); fitTimer = setTimeout(autoFit, wait); }
  function autoFit() {
    if (userZoomed || first) return;
    var tr = fitTransform(); if (!tr) return;
    if (lastFit && Math.abs(tr.k / lastFit.k - 1) < 0.03 && Math.abs(tr.x - lastFit.x) < 12 && Math.abs(tr.y - lastFit.y) < 12) return;
    fit(true);
  }

  // ------------------------------------------------------------------ model
  // The centre shows instances, or instance groups; a group clicked open
  // keeps its hub and brings its members in around it, and a job that ran
  // on one of them links from the member instead of the hub.
  var expanded = {};
  function byGroups() { return groupsToggle.checked; }
  function sourceKey(j) {
    if (!byGroups()) return j.node ? 'i:' + j.node : null;
    if (j.instance_group == null) return null;
    var gk = 'g:' + j.instance_group;
    return expanded[j.instance_group] && j.node && byKey['m:' + j.instance_group + ':' + j.node] ? 'm:' + j.instance_group + ':' + j.node : gk;
  }
  function usage(o) {
    var cap = +o.capacity || 0, used = +o.consumed_capacity || 0;
    return cap > 0 ? Math.min(1, used / cap) : (used > 0 ? 1 : 0);
  }
  // Now: the jobs under way, and for LINGER after it ends, a job the page
  // saw under way, long enough for its ripple.
  var LINGER = 5000, endedAt = {}, lingerTimer = null;
  function isNow() { return windowSel.value === '0'; }
  function jobKey(j) { return j.type + ':' + j.id; }
  function active(j) { return RUNNING[j.status] || QUEUED[j.status]; }
  function noteEnded(data) {
    if (!isNow()) return;
    var at = Date.now();
    data.jobs.forEach(function (j) {
      var k = jobKey(j);
      if (active(j) || k in endedAt) return;
      var before = prevJobs && prevJobs[k];
      endedAt[k] = before && active(before) ? at : 0;
    });
  }
  function visible(data) {
    if (!isNow()) return data;
    var at = Date.now(), next = Infinity;
    var jobs = data.jobs.filter(function (j) {
      if (active(j)) return true;
      var left = (endedAt[jobKey(j)] || 0) + LINGER - at;
      if (left > 0) { next = Math.min(next, left); return true; }
      return false;
    });
    clearTimeout(lingerTimer);
    if (next < Infinity) lingerTimer = setTimeout(function () { if (snapshot) build(snapshot); }, next + 50);
    return Object.assign({}, data, { jobs: jobs });
  }

  function jobsLabel() { return isNow() ? t('Active jobs') : t('Jobs in window'); }

  function build(data) {
    data = visible(data);
    $('[data-radar-jobs-label]').textContent = jobsLabel();
    var keep = {};
    var next = [], tethers = [];
    function node(key, init) {
      var n = byKey[key];
      if (!n) { n = init(); n.key = key; byKey[key] = n; n.fresh = true; } else { n.fresh = false; }
      keep[key] = true; next.push(n); return n;
    }
    function instance(key, i, near) {
      var n = node(key, function () {
        var a = Math.random() * 2 * Math.PI;
        return { kind: 'instance', x: (near ? near.x : 0) + Math.cos(a) * 40, y: (near ? near.y : 0) + Math.sin(a) * 40 };
      });
      n.data = i;
      n.used = usage(i);
      n.down = !i.enabled || (i.node_state && i.node_state !== 'ready');
      n.r = (near ? 16 : 22) + Math.min(near ? 10 : 16, Math.sqrt(+i.capacity || 0));
      return n;
    }
    var instByHost = {};
    data.instances.forEach(function (i) { instByHost[i.hostname] = i; });
    if (byGroups()) {
      (data.instance_groups || []).forEach(function (g) {
        var hub = node('g:' + g.id, function () {
          var a = Math.random() * 2 * Math.PI;
          return { kind: 'group', x: Math.cos(a) * 40, y: Math.sin(a) * 40 };
        });
        hub.data = g;
        hub.used = usage(g);
        hub.down = !g.is_container_group && !(+g.capacity > 0);
        hub.r = 26 + Math.min(20, Math.sqrt(+g.capacity || 0));
        if (!expanded[g.id]) return;
        (g.instances || []).forEach(function (h) {
          if (!instByHost[h]) return;
          var m = instance('m:' + g.id + ':' + h, instByHost[h], hub);
          m.parent = hub;
          tethers.push({ key: hub.key + '>' + m.key, source: hub.key, target: m.key });
        });
      });
    } else {
      data.instances.forEach(function (i) { instance('i:' + i.hostname, i, null); });
    }

    // Links: one per (instance or group, inventory) with the jobs between them.
    var linkMap = {}, invJobs = {};
    data.jobs.forEach(function (j) {
      var ik = 'v:' + j.inventory;
      (invJobs[ik] = invJobs[ik] || []).push(j);
      var sk = sourceKey(j);
      if (!sk) return;
      var key = sk + '|' + ik;
      var l = linkMap[key] || (linkMap[key] = { key: key, source: sk, target: ik, jobs: [], running: 0, failed: 0 });
      l.jobs.push(j);
      if (RUNNING[j.status]) l.running++;
      if (FAILED[j.status]) l.failed++;
    });
    var showIdle = idleToggle.checked;
    var invList = data.inventories.filter(function (v) { return showIdle || invJobs['v:' + v.id]; });
    invList.forEach(function (v) {
      var n = node('v:' + v.id, function () { return { kind: 'inventory', angle: null, x: 0, y: -ringR }; });
      n.data = v;
      n.jobs = invJobs[n.key] || [];
      n.queued = n.jobs.filter(function (j) { return QUEUED[j.status]; }).length;
      n.running = n.jobs.filter(function (j) { return RUNNING[j.status]; }).length;
      n.r = 9;
    });
    Object.keys(byKey).forEach(function (k) { if (!keep[k]) delete byKey[k]; });

    var nextLinks = Object.keys(linkMap).map(function (k) { return linkMap[k]; })
      .filter(function (l) { return byKey[l.source] && byKey[l.target]; });
    var maxJobs = Math.max(5, d3.max(nextLinks, function (l) { return l.jobs.length; }) || 0);
    $('[data-radar-legend-max]').textContent = String(maxJobs);
    nextLinks.forEach(function (l) {
      var f = Math.log(1 + l.jobs.length) / Math.log(1 + maxJobs);
      l.heat = f;
      l.color = HEAT(f);
      l.width = 1.5 + 11 * f;
    });
    var keys = function (a) { return a.map(function (l) { return l.key; }).sort().join(); };
    // Only a change in the hubs (or a group opened or closed) wakes the
    // physics.
    var hubs = function (a) { return a.filter(isHub).map(function (n) { return n.key; }).sort().join(); };
    var structural = hubs(next) !== hubs(nodes) || keys(tethers) !== keys(tetherLinks);
    nodes = next; links = nextLinks; tetherLinks = tethers;
    // Each inventory remembers the colour of its busiest link.
    nodes.forEach(function (n) { if (n.kind === 'inventory') { n.color = null; n.heat = -1; } });
    links.forEach(function (l) { var v = byKey[l.target]; if (l.heat > v.heat) { v.heat = l.heat; v.color = l.color; } });

    sim.nodes(nodes);
    sim.force('link').links(tethers.map(function (l) { return { source: l.source, target: l.target }; }));
    placeRing(true);
    if (structural) sim.alpha(0.5).restart();
    render();
    autoFitSoon(structural ? 1800 : 800);
    stats(data);
  }

  // ------------------------------------------------------------------ render
  var linkSel = linkLayer.selectAll('path'), nodeSel = nodeLayer.selectAll('g');

  // A group is a hexagon, an instance a circle.
  function hexPath(r) {
    return d3.range(6).map(function (k) { var a = Math.PI / 6 + k * Math.PI / 3; return (k ? 'L' : 'M') + (r * Math.cos(a)) + ',' + (r * Math.sin(a)); }).join('') + 'Z';
  }
  function bodyPath(d) { return d.kind === 'group' ? hexPath(d.r * 1.08) : d3.arc()({ innerRadius: 0, outerRadius: d.r, startAngle: 0, endAngle: 2 * Math.PI }); }
  // An inventory is a square, a smart inventory a triangle, a constructed
  // one a diamond.
  function invShape(kind, r) {
    if (kind === 'smart') return 'M0,' + (-r * 1.3) + 'L' + (r * 1.25) + ',' + (r * 0.9) + 'L' + (-r * 1.25) + ',' + (r * 0.9) + 'Z';
    if (kind === 'constructed') return 'M0,' + (-r * 1.35) + 'L' + (r * 1.35) + ',0L0,' + (r * 1.35) + 'L' + (-r * 1.35) + ',0Z';
    return 'M' + (-r) + ',' + (-r) + 'H' + r + 'V' + r + 'H' + (-r) + 'Z';
  }
  function isHub(d) { return d.kind !== 'inventory'; }
  var tetherSel = tetherLayer.selectAll('line');

  function render() {
    tetherSel = tetherLayer.selectAll('line').data(tetherLinks, function (l) { return l.key; })
      .join('line').attr('stroke', 'var(--ascender-radar-idle)').style('stroke', 'var(--ascender-radar-idle)')
      .attr('stroke-width', 1.5).attr('stroke-dasharray', '2 4');
    linkSel = linkLayer.selectAll('path.ascender-radar__link').data(links, function (l) { return l.key; })
      .join(function (enter) { return enter.append('path').attr('class', 'ascender-radar__link').attr('stroke-width', 0).attr('opacity', 0); })
      .classed('is-running', function (l) { return l.running > 0; })
      .attr('stroke', function (l) { return l.color; })
      .attr('stroke-width', function (l) { return l.width; })
      .attr('opacity', function (l) { return l.running ? 0.95 : 0.55; })
      .on('mouseenter', function (e, l) { showTip(e, linkTip(l)); highlight(l); })
      .on('mousemove', moveTip)
      .on('mouseleave', function () { hideTip(); highlight(null); });

    nodeSel = nodeLayer.selectAll('g.ascender-radar__node').data(nodes, function (d) { return d.key; })
      .join(function (enter) {
        var g = enter.append('g').attr('class', function (d) { return 'ascender-radar__node ascender-radar__' + d.kind; });
        g.filter(isHub).each(function () {
          var s = d3.select(this);
          s.append('circle').attr('class', 'pulse').attr('fill', 'none').attr('stroke-width', 2);
          s.append('circle').attr('class', 'halo').attr('filter', 'url(#radar-glow)').attr('opacity', 0.35);
          s.append('circle').attr('class', 'track').attr('fill', 'none').style('stroke', 'var(--ascender-radar-ring)').attr('stroke-width', 4);
          s.append('path').attr('class', 'arc');
          s.append('path').attr('class', 'body').attr('stroke', '#fff').attr('stroke-width', 2);
          s.append('text').attr('class', 'sym').attr('text-anchor', 'middle').attr('dominant-baseline', 'central')
            .attr('fill', '#fff').attr('font-weight', 700).attr('font-size', '13px').style('pointer-events', 'none');
          s.append('text').attr('class', 'ascender-radar__label').attr('text-anchor', 'middle');
        });
        g.filter(function (d) { return d.kind === 'inventory'; }).each(function () {
          var s = d3.select(this);
          s.append('circle').attr('class', 'queued').attr('r', 3).attr('fill', '#f0ab00');
          s.append('path').attr('class', 'shape').attr('stroke-width', 1.5).attr('stroke-linejoin', 'round');
          s.append('text').attr('class', 'ascender-radar__label').attr('dominant-baseline', 'central');
        });
        g.attr('opacity', 0).transition().duration(500).attr('opacity', 1);
        return g;
      })
      .on('mouseenter', function (e, d) { showTip(e, tipFor(d)); highlight(d); noteTap(d); })
      .on('mousemove', moveTip)
      .on('mouseleave', function () { hideTip(); highlight(null); })
      .on('click', function (e, d) {
        if (e.defaultPrevented || firstTap(e, d)) return;
        if (d.kind === 'group' && !e.shiftKey && !tapOpens(d)) {
          if (expanded[d.data.id]) delete expanded[d.data.id]; else expanded[d.data.id] = true;
          hideTip(); highlight(null);
          if (snapshot) build(snapshot);
          return;
        }
        location.href = d.kind === 'group' ? '/instance_groups/' + (d.data.is_container_group ? 'container_group/' : '') + d.data.id + '/details'
          : d.kind === 'instance' ? '/instances/' + d.data.id + '/details'
          : '/inventories/' + (INV_PATH[d.data.kind] || 'inventory') + '/' + d.data.id + '/details';
      })
      .call(d3.drag()
        .filter(function (e, d) { return d.kind !== 'inventory' && !e.button; })
        .on('start', function (e, d) { if (!e.active) sim.alphaTarget(0.2).restart(); d.fx = d.x; d.fy = d.y; })
        .on('drag', function (e, d) { d.fx = e.x; d.fy = e.y; })
        .on('end', function (e, d) { if (!e.active) sim.alphaTarget(0); d.fx = null; d.fy = null; }));

    var inst = nodeSel.filter(isHub);
    inst.each(function (d) {
      var s = d3.select(this);
      var color = d.down ? '#8a8d90' : CAPACITY(d.used);
      var arcR = d.r + 6;
      s.select('.halo').attr('r', d.r + 4).attr('fill', color);
      s.select('.track').attr('r', arcR);
      s.select('.arc').attr('fill', color)
        .transition().duration(700)
        .attr('d', d3.arc()({ innerRadius: arcR - 2, outerRadius: arcR + 2, startAngle: 0, endAngle: Math.max(0.0001, d.used) * 2 * Math.PI, cornerRadius: 2 }));
      s.select('.body').attr('d', bodyPath(d)).attr('stroke-dasharray', d.down ? '4 3' : null)
        .attr('stroke-width', d.kind === 'group' && expanded[d.data.id] ? 4 : 2)
        .transition().duration(700).attr('fill', color);
      s.select('.sym').text(d.kind === 'group' ? (d.data.is_container_group ? 'K8s' : String((d.data.instances || []).length)) : SYMBOL[d.data.node_type] || '?')
        .attr('font-size', d.parent ? '11px' : '13px');
      s.select('.ascender-radar__label').attr('y', d.r + (d.parent ? 18 : 22)).attr('font-weight', d.kind === 'group' ? 600 : null)
        .text(trunc(d.kind === 'group' ? d.data.name : d.data.hostname, 24));
      var pulse = s.select('.pulse').attr('stroke', color);
      var busy = (+d.data.jobs_running || 0) > 0;
      pulse.selectAll('animate').remove();
      if (busy && !d.down) {
        pulse.attr('r', d.r);
        pulse.append('animate').attr('attributeName', 'r').attr('from', d.r).attr('to', d.r + 26).attr('dur', '1.8s').attr('repeatCount', 'indefinite');
        pulse.append('animate').attr('attributeName', 'opacity').attr('from', 0.8).attr('to', 0).attr('dur', '1.8s').attr('repeatCount', 'indefinite');
      } else {
        pulse.attr('opacity', 0);
      }
    });

    var inv = nodeSel.filter(function (d) { return d.kind === 'inventory'; });
    inv.classed('is-idle', function (d) { return !d.jobs.length; });
    inv.select('.shape')
      .attr('d', function (d) { return invShape(d.data.kind, d.r); })
      .style('fill', 'var(--ascender-radar-inv)')
      .style('stroke', function (d) { return d.color || 'var(--ascender-radar-idle)'; })
      .attr('stroke-width', function (d) { return d.running ? 3 : 1.5; });
    inv.select('.queued').attr('cx', function (d) { return d.r; }).attr('cy', function (d) { return -d.r; })
      .attr('opacity', function (d) { return d.queued ? 1 : 0; });
    inv.select('text').text(function (d) { return trunc(d.data.name, 22); })
      .each(function (d) { d.labelW = this.getComputedTextLength(); });
    inst.select('.ascender-radar__label').each(function (d) { d.labelW = this.getComputedTextLength(); });

    dots();
    applyHighlight(true);
    $('[data-radar-empty]').hidden = nodes.length > 0;
    ticked();
  }

  function ticked() {
    linkSel.attr('d', linkPath);
    tetherSel.each(function (l) {
      var a = byKey[l.source], b = byKey[l.target]; if (!a || !b) return;
      this.setAttribute('x1', a.x); this.setAttribute('y1', a.y); this.setAttribute('x2', b.x); this.setAttribute('y2', b.y);
    });
    nodeSel.attr('transform', function (d) { return 'translate(' + d.x + ',' + d.y + ')'; });
    // An inventory's label points away from the centre along its radius,
    // turned over on the left so that it reads left to right.
    nodeSel.filter(function (d) { return d.kind === 'inventory'; }).select('text').each(function (d) {
      var a = d.angle == null ? Math.atan2(d.y, d.x) : d.angle;
      var right = Math.cos(a) >= 0, deg = a * 180 / Math.PI + (right ? 0 : 180);
      this.setAttribute('x', right ? d.r + 6 : -d.r - 6);
      this.setAttribute('text-anchor', right ? 'start' : 'end');
      this.setAttribute('transform', 'rotate(' + deg.toFixed(2) + ')');
    });
  }

  function ends(l) { return { s: byKey[l.source.key || l.source], t: byKey[l.target.key || l.target] }; }
  function linkPath(l) {
    var e = ends(l); if (!e.s || !e.t) return '';
    var mx = (e.s.x + e.t.x) / 2, my = (e.s.y + e.t.y) / 2;
    var dx = e.t.x - e.s.x, dy = e.t.y - e.s.y;
    // A gentle curve, bending the same way for every link.
    return 'M' + e.s.x + ',' + e.s.y + 'Q' + (mx - dy * 0.15) + ',' + (my + dx * 0.15) + ' ' + e.t.x + ',' + e.t.y;
  }

  // ------------------------------------------------------------------ motion
  // Running jobs: dots travel each running link from instance to inventory.
  var dotData = [];
  function dots() {
    dotData = [];
    links.forEach(function (l) {
      for (var i = 0; i < Math.min(l.running, 6); i++) dotData.push({ link: l, offset: i / Math.min(l.running, 6), key: l.key + '#' + i });
    });
    dotLayer.selectAll('circle').data(dotData, function (d) { return d.key; })
      .join('circle').attr('r', function (d) { return 2.5 + d.link.width / 4; }).attr('fill', '#73bcf7').attr('filter', 'url(#radar-glow)');
  }
  var pathEl = document.createElementNS('http://www.w3.org/2000/svg', 'path');
  d3.timer(function (elapsed) {
    sweep.attr('transform', 'rotate(' + ((elapsed / 40) % 360) + ')');
    if (!dotData.length) return;
    var paths = {};
    dotLayer.selectAll('circle').each(function (d) {
      var p = paths[d.link.key];
      if (!p) { pathEl.setAttribute('d', linkPath(d.link)); p = paths[d.link.key] = { len: pathEl.getTotalLength(), d: pathEl.getAttribute('d') }; }
      pathEl.setAttribute('d', p.d);
      var f = ((elapsed / 2200) + d.offset) % 1;
      var pt = pathEl.getPointAtLength(f * p.len);
      this.setAttribute('cx', pt.x); this.setAttribute('cy', pt.y);
      this.setAttribute('opacity', Math.sin(f * Math.PI));
    });
  });

  // A job that just started sends a comet down its link; one that just
  // finished sends a ripple out from its inventory.
  function effects(data) {
    var now = {};
    data.jobs.forEach(function (j) { now[j.type + ':' + j.id] = j; });
    if (!prevJobs) { prevJobs = now; return; }
    data.jobs.forEach(function (j) {
      var k = j.type + ':' + j.id, before = prevJobs[k];
      var sk = sourceKey(j);
      if (RUNNING[j.status] && (!before || !RUNNING[before.status]) && sk) comet(sk + '|v:' + j.inventory);
      if (j.finished && (!before || !before.finished)) ripple('v:' + j.inventory, FAILED[j.status] ? '#c9190b' : j.status === 'canceled' ? '#8a8d90' : '#3e8635');
    });
    prevJobs = now;
  }
  function comet(linkKey) {
    var l = links.filter(function (x) { return x.key === linkKey; })[0];
    if (!l) return;
    var c = fxLayer.append('circle').attr('r', 7).attr('fill', '#fff').attr('filter', 'url(#radar-glow)')
      .classed('ascender-radar__dim', !!lit && !lit.links[linkKey]);
    c.transition().duration(1200).ease(d3.easeCubicInOut).attrTween('transform', function () {
      return function (f) {
        pathEl.setAttribute('d', linkPath(l));
        var p = pathEl.getPointAtLength(f * pathEl.getTotalLength());
        return 'translate(' + p.x + ',' + p.y + ')';
      };
    }).remove();
  }
  function ripple(nodeKey, color) {
    var n = byKey[nodeKey]; if (!n) return;
    for (var i = 0; i < 2; i++) {
      fxLayer.append('circle').attr('cx', n.x).attr('cy', n.y).attr('r', n.r).attr('fill', 'none')
        .classed('ascender-radar__dim', !!lit && !lit.nodes[nodeKey])
        .attr('stroke', color).attr('stroke-width', 3).attr('opacity', 0.9)
        .transition().delay(i * 250).duration(1400).ease(d3.easeCubicOut)
        .attr('r', n.r + 40).attr('opacity', 0).attr('stroke-width', 0.5).remove();
    }
  }

  // ------------------------------------------------------------------ hover
  // The hovered node or link, by key, and what it lights: applied again on
  // every redraw, so that links, dots and effects that arrive while it is
  // hovered fade with the rest.
  var lit = null;
  function highlight(target) {
    hovered = target ? { key: target.key, link: !target.kind } : null;
    applyHighlight(false);
  }
  function applyHighlight(refreshTip) {
    lit = null;
    var target = hovered && (hovered.link ? links.filter(function (l) { return l.key === hovered.key; })[0] : byKey[hovered.key]);
    if (hovered && !target) { hovered = null; hideTip(); }
    if (target) {
      lit = { nodes: {}, links: {}, tethers: {} };
      if (hovered.link) {
        lit.links[target.key] = true; lit.nodes[target.source] = lit.nodes[target.target] = true;
      } else {
        lit.nodes[target.key] = true;
        links.forEach(function (l) { if (l.source === target.key || l.target === target.key) { lit.links[l.key] = true; lit.nodes[l.source] = lit.nodes[l.target] = true; } });
        tetherLinks.forEach(function (l) { if (l.source === target.key || l.target === target.key) { lit.tethers[l.key] = true; lit.nodes[l.source] = lit.nodes[l.target] = true; } });
      }
      if (refreshTip && !tooltip.hidden) tooltip.innerHTML = tipFor(target);
    }
    nodeSel.classed('ascender-radar__dim', function (d) { return !!lit && !lit.nodes[d.key]; });
    linkSel.classed('ascender-radar__dim', function (l) { return !!lit && !lit.links[l.key]; });
    tetherSel.classed('ascender-radar__dim', function (l) { return !!lit && !lit.tethers[l.key]; });
    dotLayer.selectAll('circle').classed('ascender-radar__dim', function (d) { return !!lit && !lit.links[d.link.key]; });
  }
  function tipFor(x) { return !x.kind ? linkTip(x) : x.kind === 'instance' ? instanceTip(x) : x.kind === 'group' ? groupTip(x) : inventoryTip(x); }
  function showTip(e, html) { tooltip.innerHTML = html; tooltip.hidden = false; moveTip(e); }
  function moveTip(e) {
    var b = root.getBoundingClientRect(), x = e.clientX - b.left + 14, y = e.clientY - b.top + 14;
    if (x + tooltip.offsetWidth > b.width) x = e.clientX - b.left - tooltip.offsetWidth - 14;
    if (y + tooltip.offsetHeight > b.height) y = e.clientY - b.top - tooltip.offsetHeight - 14;
    var min = desktop.matches ? -Infinity : 0;
    tooltip.style.left = Math.max(min, x) + 'px'; tooltip.style.top = Math.max(min, y) + 'px';
  }
  function hideTip() { tooltip.hidden = true; tapped = null; }
  // A finger has no hover: the first tap on a node shows its details, and
  // a second one does what a click does. iOS may keep the first tap's click
  // back once the details show, so the tap is noted as it enters the node.
  var byTouch = false, tapped = null, tappedAt = 0;
  var desktop = window.ASCENDER.ui.desktop;
  root.addEventListener('pointerdown', function (e) { byTouch = e.pointerType === 'touch' && !desktop.matches; }, true);
  function noteTap(d) { var k = d.kind + ':' + d.data.id; if (byTouch && tapped !== k) { tapped = k; tappedAt = Date.now(); } }
  function firstTap(e, d) {
    if (!byTouch) return false;
    noteTap(d);
    if (Date.now() - tappedAt > 300) return false;
    showTip(e, tipFor(d)); highlight(d);
    return true;
  }
  // A group with nothing to expand opens its details on the second tap.
  function tapOpens(d) { return byTouch && (d.data.is_container_group || !(d.data.instances || []).length); }
  function jobList(jobs) {
    var sorted = jobs.slice().sort(function (a, b) { return (RUNNING[b.status] ? 1 : 0) - (RUNNING[a.status] ? 1 : 0) || b.id - a.id; });
    var shown = sorted.slice(0, 8).map(function (j) {
      var cls = RUNNING[j.status] ? 'is-running' : FAILED[j.status] ? 'is-failed' : j.status === 'successful' ? 'is-successful' : '';
      return '<li>' + esc(j.id) + ' - ' + esc(trunc(j.name, 34)) + ' <span class="' + cls + '">' + esc(t(cap(j.status))) + '</span></li>';
    }).join('');
    return '<ul>' + shown + (sorted.length > 8 ? '<li>' + esc(t('{0} more', { 0: sorted.length - 8 })) + '</li>' : '') + '</ul>';
  }
  function instanceTip(d) {
    var i = d.data;
    return '<h4>' + esc(i.hostname) + '</h4>' +
      '<div>' + esc(t('Node type')) + ': ' + esc(i.node_type) + '</div>' +
      '<div>' + esc(t('Status')) + ': ' + esc(i.enabled ? i.node_state : t('Disabled')) + '</div>' +
      '<div>' + esc(t('Capacity used')) + ': <b>' + Math.round(d.used * 100) + '%</b> (' + esc(i.consumed_capacity) + ' / ' + esc(i.capacity) + ')</div>' +
      '<div>' + esc(t('Running jobs')) + ': ' + esc(i.jobs_running || 0) + '</div>';
  }
  function groupTip(d) {
    var g = d.data;
    return '<h4>' + esc(g.name) + '</h4>' +
      '<div>' + esc(g.is_container_group ? t('Container group') : t('Instance group')) + (g.is_container_group ? '' : ', ' + (g.instances || []).length + ' ' + esc(t('Instances')).toLowerCase()) + '</div>' +
      '<div>' + esc(t('Capacity used')) + ': <b>' + Math.round(d.used * 100) + '%</b> (' + esc(g.consumed_capacity) + ' / ' + esc(g.capacity) + ')</div>' +
      '<div>' + esc(t('Running jobs')) + ': ' + esc(g.jobs_running || 0) + '</div>' +
      '<div class="ascender-radar__hint">' + esc(g.is_container_group || !(g.instances || []).length ? t('Shift+click for details') : expanded[g.id] ? t('Click to collapse, Shift+click for details') : t('Click to expand, Shift+click for details')) + '</div>';
  }
  function inventoryTip(d) {
    var v = d.data;
    return '<h4>' + esc(v.name) + '</h4>' +
      '<div>' + esc(t('Hosts')) + ': ' + esc(v.total_hosts) + '</div>' +
      '<div>' + esc(jobsLabel()) + ': ' + d.jobs.length + (d.queued ? ' (' + d.queued + ' ' + esc(t('Pending')).toLowerCase() + ')' : '') + '</div>' +
      (d.jobs.length ? jobList(d.jobs) : '');
  }
  function linkTip(l) {
    var e = ends(l);
    return '<h4>' + esc(e.s.data.hostname) + ' &rarr; ' + esc(e.t.data.name) + '</h4>' +
      '<div>' + l.jobs.length + ' ' + esc(t('Jobs')).toLowerCase() + (l.running ? ', <span class="is-running">' + l.running + ' ' + esc(t('Running')).toLowerCase() + '</span>' : '') +
      (l.failed ? ', <span class="is-failed">' + l.failed + ' ' + esc(t('Failed')).toLowerCase() + '</span>' : '') + '</div>' + jobList(l.jobs);
  }
  function trunc(s, n) { s = String(s == null ? '' : s); return s.length > n ? s.slice(0, n - 1) + '…' : s; }
  function cap(s) { s = String(s || ''); return s.charAt(0).toUpperCase() + s.slice(1); }

  function stats(data) {
    var c = { running: 0, pending: 0, successful: 0, failed: 0 };
    data.jobs.forEach(function (j) {
      if (RUNNING[j.status]) c.running++; else if (QUEUED[j.status]) c.pending++;
      else if (j.status === 'successful') c.successful++; else if (FAILED[j.status]) c.failed++;
    });
    var capTotal = d3.sum(data.instances, function (i) { return +i.capacity || 0; });
    var used = d3.sum(data.instances, function (i) { return +i.consumed_capacity || 0; });
    c.capacity = (capTotal ? Math.round(100 * used / capTotal) : 0) + '%';
    Object.keys(c).forEach(function (k) { var el = $('[data-radar-stat="' + k + '"]'); if (el) el.textContent = c[k]; });
  }

  // ------------------------------------------------------------------ data
  var loading = false, again = false, first = true, timer = null;
  function load() {
    if (loading) { again = true; return; }
    loading = true;
    (demo ? Promise.resolve(demo.snapshot()) : fetch('/job_radar/data?window=' + encodeURIComponent(windowSel.value), { credentials: 'same-origin', headers: { Accept: 'application/json' } })
      .then(function (r) { if (!r.ok) throw new Error(r.status); return r.json(); }))
      .then(function (data) {
        snapshot = data;
        if (groupsPref === null && first) groupsToggle.checked = data.instances.length > 15;
        noteEnded(data);
        build(data);
        effects(data);
        if (first) { first = false; setTimeout(function () { fit(true); }, 900); }
      })
      .catch(function () {})
      .then(function () { loading = false; if (again) { again = false; load(); } });
  }
  function soon() { clearTimeout(timer); timer = setTimeout(load, 400); }

  function setLive(on) {
    live.classList.toggle('is-live', on);
    liveText.textContent = on ? t('Live') : t('Reconnecting...');
  }
  // A server that refused the user ({"close": true}: signed out, or too many
  // sockets) is not retried.
  var backoff = 1000, opened = 0, refused = false;
  function connect() {
    var ws;
    opened++;
    try { ws = new WebSocket((location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/websocket/'); } catch (e) { return; }
    ws.onmessage = function (e) {
      var d; try { d = JSON.parse(e.data); } catch (err) { return; }
      if (d.close) { refused = true; return; }
      if (d.accept) {
        ws.send(JSON.stringify({ xrftoken: (window.ASCENDER || {}).csrf, groups: { jobs: ['status_changed'] } }));
        setLive(true); backoff = 1000; return;
      }
      // Not the first socket: what changed while none was subscribed never
      // arrives (the first may have failed before subscribing), so the
      // picture is read again now this one is.
      if (d.groups_current) { if (opened > 1) soon(); return; }
      if (d.group_name === 'jobs' && d.type !== 'workflow_job' && d.type !== 'workflow_approval') soon();
    };
    ws.onclose = function () { setLive(false); if (refused) return; setTimeout(connect, backoff); backoff = Math.min(backoff * 2, 30000); };
  }

  try { var w = localStorage.getItem('jobRadar.window'); if (w !== null && windowSel.querySelector('option[value="' + w + '"]')) windowSel.value = w; } catch (e) { /* no storage */ }
  windowSel.addEventListener('change', function () {
    try { localStorage.setItem('jobRadar.window', windowSel.value); } catch (e) { /* no storage */ }
    prevJobs = null; endedAt = {}; load();
  });
  idleToggle.addEventListener('change', function () { if (snapshot) build(snapshot); });
  // The view by group is the default past 15 instances, until the viewer
  // picks one.
  var groupsPref = null;
  try { groupsPref = localStorage.getItem('jobRadar.groups'); } catch (e) { /* no storage */ }
  if (groupsPref !== null) groupsToggle.checked = groupsPref === '1';
  groupsToggle.addEventListener('change', function () {
    try { localStorage.setItem('jobRadar.groups', groupsToggle.checked ? '1' : '0'); } catch (e) { /* no storage */ }
    groupsPref = groupsToggle.checked ? '1' : '0';
    if (snapshot) { build(snapshot); setTimeout(function () { fit(true); }, 900); }
  });
  $('[data-radar-legend-toggle]').addEventListener('change', function (e) { $('[data-radar-legend]', root).hidden = !e.target.checked; });
  // On a phone the legend would cover the radar: it starts off, a tap away.
  if (window.ASCENDER.ui.phone.matches) $('[data-radar-legend-toggle]').click();
  $('[data-radar-fit]').addEventListener('click', function () { fit(true); });
  if (window.ResizeObserver) new ResizeObserver(function () { resize(); }).observe(root); else window.addEventListener('resize', resize);
  setInterval(function () { if (!document.hidden) load(); }, 20000);
  document.addEventListener('visibilitychange', function () { if (!document.hidden) load(); });

  // ?demo=1: a made-up cluster with jobs starting and finishing, to see
  // the picture under load without one.
  var demo = /[?&]demo=1\b/.test(location.search) ? makeDemo() : null;
  function makeDemo() {
    var inst = [];
    var pad2 = function (n) { return String(n).padStart(2, '0'); };
    for (var c = 1; c <= 3; c++) inst.push({ hostname: 'ctl-' + pad2(c) + '.example.com', node_type: 'control' });
    for (var x = 1; x <= 18; x++) inst.push({ hostname: 'exec-' + pad2(x) + '.example.com', node_type: x === 9 ? 'hybrid' : 'execution' });
    inst.forEach(function (i, k) { i.id = k + 1; i.node_state = k === 16 ? 'unavailable' : 'ready'; i.enabled = true; i.capacity = 40 + (k % 5) * 12; i.consumed_capacity = 0; i.jobs_running = 0; });
    var hosts = function (from, to) { return inst.slice(from, to).map(function (i) { return i.hostname; }); };
    var groups = [
      { id: 1, name: 'controlplane', instances: hosts(0, 3) },
      { id: 2, name: 'default', instances: hosts(0, 21) },
      { id: 3, name: 'us-east', instances: hosts(3, 9) },
      { id: 4, name: 'us-west', instances: hosts(9, 15) },
      { id: 5, name: 'edge', instances: hosts(15, 21) },
      { id: 6, name: 'k8s-burst', instances: [], is_container_group: true, capacity: 0 }
    ];
    var names = ['Production', 'Staging', 'Dev Lab', 'Edge Routers', 'Core Switches', 'Databases', 'Web Tier', 'Kubernetes Nodes', 'AWS us-east-1', 'AWS us-west-2', 'Azure Prod', 'GCP Analytics', 'Branch Offices', 'Firewalls', 'Storage Arrays', 'VDI Pool', 'Monitoring', 'Build Agents', 'DMZ', 'Rocky Linux Fleet', 'Windows Servers', 'Load Balancers', 'IoT Gateways', 'Backup Targets', 'Retail Stores', 'Lab Switches', 'HPC Cluster', 'Mail Relays', 'Print Servers', 'Jump Hosts'];
    var inv = names.map(function (n, i) { return { id: i + 1, name: n, kind: i % 9 === 4 ? 'smart' : i % 11 === 7 ? 'constructed' : '', total_hosts: 5 + ((i * 37) % 300) }; });
    var weight = inv.map(function (v, i) { return 1 / (1 + i * 0.35); });
    var jobs = [], nextId = 1000;
    function pick(arr, w) { var sum = w ? d3.sum(w) : arr.length, r = Math.random() * sum; for (var i = 0; i < arr.length; i++) { r -= w ? w[i] : 1; if (r <= 0) return arr[i]; } return arr[0]; }
    var byHost = {}; inst.forEach(function (i) { byHost[i.hostname] = i; });
    // A job's group, then a ready member of it (none for the container group).
    function place(j) {
      var g = pick(groups.slice(1), [3, 4, 4, 3, 1]);
      var ready = g.instances.filter(function (h) { return byHost[h].node_state === 'ready' && byHost[h].node_type !== 'control'; });
      j.instance_group = g.id; j.node = ready.length ? pick(ready) : '';
    }
    for (var k = 0; k < 120; k++) { var j0 = { id: nextId++, type: 'job', name: 'Nightly patching', status: Math.random() < 0.1 ? 'failed' : 'successful', inventory: pick(inv, weight).id, finished: 'x' }; place(j0); jobs.push(j0); }
    return {
      snapshot: function () {
        jobs.forEach(function (j) {
          if (j.status === 'pending' && Math.random() < 0.5) { j.status = 'running'; place(j); }
          else if (j.status === 'running' && Math.random() < 0.1) { j.status = Math.random() < 0.15 ? 'failed' : 'successful'; j.finished = 'x'; }
        });
        for (var n = Math.floor(Math.random() * 6); n > 0; n--) jobs.push({ id: nextId++, type: 'job', name: pick(['Deploy app', 'Gather facts', 'Rotate certs', 'Patch kernel', 'Compliance scan'], [3, 2, 1, 2, 2]), status: 'pending', inventory: pick(inv, weight).id, node: '', instance_group: null });
        inst.forEach(function (i) {
          i.jobs_running = jobs.filter(function (j) { return j.status === 'running' && j.node === i.hostname; }).length;
          i.consumed_capacity = Math.min(i.capacity, i.jobs_running * 11);
        });
        groups.forEach(function (g) {
          var running = jobs.filter(function (j) { return j.status === 'running' && j.instance_group === g.id; }).length;
          if (g.is_container_group) { g.consumed_capacity = 0; g.jobs_running = running; return; }
          g.capacity = d3.sum(g.instances, function (h) { return byHost[h].capacity; });
          g.consumed_capacity = d3.sum(g.instances, function (h) { return byHost[h].consumed_capacity; });
          g.jobs_running = running;
        });
        return JSON.parse(JSON.stringify({ instances: inst, instance_groups: groups, inventories: inv, jobs: jobs.slice(-500) }));
      }
    };
  }

  resize();
  load();
  if (demo) { setLive(true); liveText.textContent = t('Demo'); setInterval(load, 1500); } else connect();
})();
