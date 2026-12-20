const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

class FakeElement {
    constructor(id = '') {
        this.id = id;
        this.dataset = {};
        this.value = '';
        this.listeners = {};
    }

    addEventListener(type, listener) {
        (this.listeners[type] ||= []).push(listener);
    }

    dispatch(type, event = {}) {
        const payload = Object.assign({
            target: this,
            currentTarget: this,
            preventDefault() {}
        }, event);
        (this.listeners[type] || []).forEach(listener => listener(payload));
    }
}

class FakeApp extends FakeElement {
    constructor() {
        super('app');
        this.elements = new Map();
        this.pageButtons = [];
        this._innerHTML = '';
    }

    set innerHTML(html) {
        this._innerHTML = html;
        this.elements.clear();
        this.pageButtons = [];

        for (const match of html.matchAll(/id="([^"]+)"/g)) {
            this.elements.set(match[1], new FakeElement(match[1]));
        }
        for (const match of html.matchAll(/<button[^>]*class="[^"]*\bpg-page\b[^"]*"[^>]*>/g)) {
            const id = /id="([^"]+)"/.exec(match[0])?.[1] || '';
            const page = /data-page="(\d+)"/.exec(match[0])?.[1] || '';
            const button = new FakeElement(id);
            button.dataset.page = page;
            this.elements.set(id, button);
            this.pageButtons.push(button);
        }
    }

    get innerHTML() {
        return this._innerHTML;
    }

    querySelector(selector) {
        return selector.startsWith('#') ? this.elements.get(selector.slice(1)) || null : null;
    }

    querySelectorAll(selector) {
        return selector === '.pg-page' ? this.pageButtons : [];
    }
}

function repositoryPage(total, repositories) {
    return {
        total,
        page: 1,
        limit: 20,
        repositories: repositories || [{
            Name: 'repo', URL: 'https://example.com/acme/repo', Type: 'repo',
            Cron: '', Storage: [], UseCache: false, AllBranches: false,
            DownloadReleases: false, DownloadIssues: false, DownloadWiki: false,
            DownloadDiscussion: false, total_runs: 0, success_runs: 0, failed_runs: 0
        }]
    };
}

function createHarness(responder, initialHash = '#/repositories') {
    const app = new FakeApp();
    const toast = new FakeElement('toast');
    const requests = [];
    const posts = [];
    let hash = initialHash;
    let hashChange = null;
    const location = {
        get hash() { return hash; },
        set hash(value) {
            hash = value;
            if (hashChange) queueMicrotask(hashChange);
        }
    };
    const document = {
        querySelector: selector => selector === '#app' ? app : selector === '#toast' ? toast : app.querySelector(selector),
        querySelectorAll: selector => app.querySelectorAll(selector),
        addEventListener() {}
    };
    const context = {
        URLSearchParams,
        document,
        location,
        fetch: async (url, opts) => {
            requests.push(url);
            if (opts.method === 'POST') posts.push({ url, body: JSON.parse(opts.body) });
            return { ok: true, status: 200, json: async () => ({ code: 200, data: responder(url) }) };
        },
        setTimeout,
        clearTimeout,
        setInterval: () => 0,
        EventSource: function () {},
        confirm: () => true
    };
    context.globalThis = context;
    context.window = context;
    context.window.addEventListener = (type, listener) => {
        if (type === 'hashchange') hashChange = listener;
    };

    vm.createContext(context);
    vm.runInContext(fs.readFileSync('web/static/js/pagination.js', 'utf8'), context);
    vm.runInContext(fs.readFileSync('web/static/js/main.js', 'utf8'), context);
    return { app, context, requests, posts };
}

test('repository page buttons request the selected page and search resets to page one', async () => {
    const harness = createHarness(() => repositoryPage(240));
    vm.runInContext("state.activeRoute = 'repositories'; state.routeEpoch = 1", harness.context);
    await vm.runInContext('renderRepositories()', harness.context);

    const pageTwo = harness.app.pageButtons.find(button => button.dataset.page === '2');
    assert.ok(pageTwo);
    pageTwo.dispatch('click');
    assert.equal(vm.runInContext('state.reposPage', harness.context), 2);

    await new Promise(resolve => setImmediate(resolve));
    assert.equal(new URL(harness.requests.at(-1), 'http://localhost').searchParams.get('page'), '2');
    const search = harness.app.querySelector('#repos-search');
    search.value = 'needle';
    harness.app.querySelector('#btn-search-repos').dispatch('click');

    assert.equal(vm.runInContext('state.reposPage', harness.context), 1);
    assert.equal(vm.runInContext('state.reposSearch', harness.context), 'needle');
    await new Promise(resolve => setImmediate(resolve));
    const searchRequest = new URL(harness.requests.at(-1), 'http://localhost').searchParams;
    assert.equal(searchRequest.get('page'), '1');
    assert.equal(searchRequest.get('search'), 'needle');
});

test('next run sorting survives route loading, direction changes and pagination', async () => {
    const harness = createHarness(() => repositoryPage(60), '#/repositories?sort=next_run&direction=asc');
    vm.runInContext('renderApp()', harness.context);
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(harness.app.querySelector('#repos-sort').value, 'next_run');

    harness.app.querySelector('#repos-direction').value = 'desc';
    harness.app.querySelector('#repos-direction').dispatch('change');
    await new Promise(resolve => setImmediate(resolve));
    harness.app.pageButtons.find(button => button.dataset.page === '2').dispatch('click');
    await new Promise(resolve => setImmediate(resolve));

    const params = new URL(harness.requests.at(-1), 'http://localhost').searchParams;
    assert.equal(params.get('sort'), 'next_run');
    assert.equal(params.get('direction'), 'desc');
    assert.equal(params.get('page'), '2');
});

test('selecting Never succeeded preserves search and resets repository pagination', async () => {
    const harness = createHarness(() => repositoryPage(60), '#/repositories?search=needle&page=2');
    vm.runInContext('renderApp()', harness.context);
    await new Promise(resolve => setImmediate(resolve));

    const health = harness.app.querySelector('#repos-health');
    const dropdown = harness.app.innerHTML.match(/<select id="repos-health">([\s\S]*?)<\/select>/)[1];
    assert.match(dropdown, /<option value="never_succeeded">Never succeeded<\/option>/);
    harness.app.querySelector('#repos-search').value = 'needle';
    health.value = 'never_succeeded';
    health.dispatch('change');
    await new Promise(resolve => setImmediate(resolve));

    const params = new URL(harness.requests.at(-1), 'http://localhost').searchParams;
    assert.equal(params.get('health'), 'never_succeeded');
    assert.equal(params.get('search'), 'needle');
    assert.equal(params.get('page'), '1');
    assert.equal(harness.app.querySelector('#repos-health').value, 'never_succeeded');
    assert.match(harness.context.location.hash, /health=never_succeeded/);
});

test('Never succeeded retries all eligible search matches, not just the current page', async () => {
    const harness = createHarness(url => url === '/api/jobs/bulk' ? { requested: 24, queued: 24 } :
        { ...repositoryPage(60), page: 2, retry_eligible_count: 24 }, '#/repositories?health=never_succeeded&search=needle&page=2');
    const confirmations = [];
    harness.context.confirm = message => {
        confirmations.push(message);
        return confirmations.length > 1;
    };
    harness.context.setTimeout = () => 0; // Do not wait for the notification to expire.
    vm.runInContext('renderApp()', harness.context);
    await new Promise(resolve => setImmediate(resolve));

    const retry = harness.app.querySelector('#btn-retry-filtered');
    assert.ok(retry);
    assert.equal(new URL(harness.requests[0], 'http://localhost').searchParams.get('page'), '2');
    assert.match(harness.app.innerHTML, /Retry filtered \(24\)/);
    retry.dispatch('click');
    assert.equal(harness.posts.length, 0, 'dismissing confirmation must not enqueue work');
    retry.dispatch('click');
    await new Promise(resolve => setImmediate(resolve));

    assert.deepEqual(confirmations, Array(2).fill('Retry 24 eligible repositories?'));
    assert.deepEqual(harness.posts, [{
        url: '/api/jobs/bulk',
        body: { selector: { search: 'needle', health: 'never_succeeded' }, expected_count: 24 }
    }]);
});

test('Never succeeded disables retry when all matches are ineligible', async () => {
    const active = { Name: 'active', URL: 'https://example.com/acme/active', health_status: 'running', last_status: 'running' };
    const harness = createHarness(() => ({ ...repositoryPage(1, [active]), retry_eligible_count: 0 }),
        '#/repositories?health=never_succeeded');
    vm.runInContext('renderApp()', harness.context);
    await new Promise(resolve => setImmediate(resolve));

    assert.match(harness.app.innerHTML, /id="btn-retry-filtered"[^>]*\bdisabled>Retry filtered \(0\)/);
});

test('an out-of-range repository page refetches the final valid page', async () => {
    const harness = createHarness(url => {
        const page = new URL(url, 'http://localhost').searchParams.get('page');
        return page === '9' ? repositoryPage(75, []) : repositoryPage(75);
    }, '#/repositories?page=9&sort=attention&direction=asc');
    vm.runInContext("state.activeRoute = 'repositories'; state.routeEpoch = 1; state.reposPage = 9", harness.context);

    await vm.runInContext('renderRepositories()', harness.context);
    await new Promise(resolve => setImmediate(resolve));

    assert.deepEqual(harness.requests.map(url => new URL(url, 'http://localhost').searchParams.get('page')), ['9', '4']);
    assert.equal(vm.runInContext('state.reposPage', harness.context), 4);
    assert.match(harness.context.location.hash, /page=4/);
});
