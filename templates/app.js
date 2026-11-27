function brollApp() {
  return {
    query: '',
    results: [],
    loading: false,
    searched: false,
    selected: null,
    searchEventSource: null,
    providerStatuses: {},
    sources: [
      { id: 'pexels', label: 'Pexels', on: true },
      { id: 'pixabay', label: 'Pixabay', on: true },
      { id: 'archive', label: 'Archive', on: true },
      { id: 'youtube', label: 'YouTube', on: true },
    ],
    library: [],
    libraryQuery: '',
    libraryLoadGeneration: 0,
    activeProjectFilter: null,
    projects: [],
    showNewProject: false,
    newProjectName: '',
    downloadModal: null,
    pendingProjectId: '',
    preview: null,
    clipDetails: null,
    clipDetailsOpener: null,
    clipProjectId: '',
    dlStates: {},
    toasts: [],
    beats: [],
    beatLoadGeneration: 0,
    activeBeatId: '',
    newBeatDescription: '',
    beatDraft: null,
    rangeDraft: null,
    exporting: false,
    refreshTimer: null,

    async init() {
      this.activeProjectFilter = localStorage.getItem('broll:activeProject') || null;
      try {
        await Promise.all([this.loadProjects(), this.loadLibrary()]);
        if (this.activeProjectFilter && this.activeProjectFilter !== 'unassigned' &&
            !this.projects.some(p => p.id === this.activeProjectFilter)) {
          this.setActiveProject(null);
        } else {
          await this.loadBeats();
        }
      } catch (err) {
        this.toast(err.message, 'error');
      }
      this.refreshTimer = setInterval(async () => {
        if (!Object.values(this.dlStates).some(state => state === 'active')) return;
        await this.update(async () => {
          await this.loadLibrary();
          await this.loadBeats();
        });
      }, 3000);
    },

    destroy() {
      clearInterval(this.refreshTimer);
      this.searchEventSource?.close();
    },

    async request(path, method = 'GET', body) {
      const options = { method };
      if (body !== undefined) {
        options.headers = { 'Content-Type': 'application/json' };
        options.body = JSON.stringify(body);
      }
      const response = await fetch(path, options);
      if (!response.ok) {
        const failure = await response.json().catch(() => ({}));
        throw new Error(failure.error || 'Request failed (' + response.status + ')');
      }
      return response;
    },

    async update(operation) {
      try {
        await operation();
      } catch (err) {
        this.toast(err.message, 'error');
      }
    },

    get projectId() {
      return this.activeProjectFilter === 'unassigned' ? null : this.activeProjectFilter;
    },

    get activeBeat() {
      return this.beats.find(beat => beat.id === this.activeBeatId);
    },

    setActiveProject(id) {
      this.activeProjectFilter = id;
      this.activeBeatId = '';
      this.beats = [];
      this.beatDraft = null;
      this.rangeDraft = null;
      this.newBeatDescription = '';
      if (id) localStorage.setItem('broll:activeProject', id);
      else localStorage.removeItem('broll:activeProject');
      this.update(() => this.loadBeats());
    },

    get filteredLibrary() {
      const query = this.libraryQuery.trim().toLowerCase();
      return this.library.filter(clip => {
        const projects = clip.project_ids || [];
        if (this.activeProjectFilter === 'unassigned' && projects.length) return false;
        if (this.projectId && !projects.includes(this.projectId)) return false;
        return [clip.title, clip.tags, clip.notes, clip.creator, clip.source]
          .some(value => (value || '').toLowerCase().includes(query));
      });
    },

    doSearch() {
      const q = this.query.trim();
      const sources = this.sources.filter(source => source.on);
      if (!q || !sources.length) return;
      this.searchEventSource?.close();
      this.loading = true;
      this.searched = true;
      this.results = [];
      this.selected = null;
      this.providerStatuses = Object.fromEntries(sources.map(source => [source.id, 'searching']));
      const params = new URLSearchParams({ q, sources: sources.map(source => source.id).join(','), stream: 'true' });
      const stream = new EventSource('/api/search?' + params);
      this.searchEventSource = stream;
      stream.addEventListener('provider', event => {
        if (this.searchEventSource !== stream) return;
        const batch = JSON.parse(event.data);
        this.providerStatuses[batch.source] = batch.status;
      });
      stream.addEventListener('results', event => {
        if (this.searchEventSource !== stream) return;
        const ids = new Set(this.results.map(clip => clip.id));
        for (const clip of JSON.parse(event.data)) {
          if (ids.has(clip.id)) continue;
          ids.add(clip.id);
          this.results.push(clip);
        }
      });
      const finish = () => {
        if (this.searchEventSource !== stream) return;
        stream.close();
        this.searchEventSource = null;
        this.loading = false;
      };
      stream.addEventListener('done', finish);
      stream.onerror = () => {
        if (this.searchEventSource !== stream) return;
        for (const source of sources) {
          if (this.providerStatuses[source.id] === 'searching') this.providerStatuses[source.id] = 'disconnected';
        }
        finish();
        this.toast('Search connection closed early', 'error');
      };
    },

    clearSearch() {
      this.searchEventSource?.close();
      this.searchEventSource = null;
      this.query = '';
      this.results = [];
      this.providerStatuses = {};
      this.searched = false;
      this.selected = null;
      this.loading = false;
    },

    externalURL(value) {
      try {
        const url = new URL(value);
        return url.protocol === 'https:' && !url.username && !url.password ? url.href : null;
      } catch (_) {
        return null;
      }
    },

    openPreview(clip) {
      const url = this.externalURL(clip.preview_url);
      if (!url) {
        this.toast('Preview unavailable. Open the source page from the result.', 'info');
        return;
      }
      if (clip.source === 'youtube' || clip.source === 'archive') {
        const expected = clip.source === 'youtube' ? 'www.youtube.com' : 'archive.org';
        if (new URL(url).hostname !== expected) return;
      }
      this.preview = { ...clip, preview_url: url };
    },

    openLocalPreview(clip) {
      const saved = this.library.find(item => item.id === clip.id) || clip;
      this.preview = { ...saved, local: true, preview_url: '/api/library/file/' + encodeURIComponent(clip.id) };
    },

    openDownloadModal(clip) {
      if (!clip?.download_url || this.dlStates[clip.id] === 'active') return;
      this.downloadModal = clip;
      this.pendingProjectId = this.projectId || '';
    },

    async confirmDownload() {
      if (!this.downloadModal) return;
      const clip = this.downloadModal;
      const project = this.pendingProjectId;
      await this.update(async () => {
        await this.queueClip(clip.id, project);
        this.downloadModal = null;
        this.pendingProjectId = '';
      });
    },

    async queueClip(id, project) {
      const record = await (await this.request('/api/download', 'POST', { id, project_id: project || null })).json();
      this.toast(record.status === 'complete' ? 'Clip added' : record.status === 'error' ? 'Use Retry in the library' : 'Download queued', 'info');
      await this.loadLibrary();
      await this.loadBeats();
    },

    dlClass(id) {
      return { active: 'dl-active', done: 'dl-done', error: 'dl-err' }[this.dlStates[id]] || '';
    },

    dlLabel(id) {
      return { active: 'Fetching…', done: 'Add to project', error: 'View in library' }[this.dlStates[id]] || 'Save';
    },

    async loadLibrary() {
      const generation = ++this.libraryLoadGeneration;
      const response = await this.request('/api/library');
      const library = await response.json();
      if (generation !== this.libraryLoadGeneration) return;
      this.library = library;
      this.dlStates = Object.fromEntries(this.library.map(clip => [
        clip.id, clip.status === 'complete' ? 'done' : clip.status === 'error' ? 'error' : 'active',
      ]));
    },

    async deleteClip(id) {
      if (!window.confirm('Delete this media file and remove it from all projects and beats?')) return;
      await this.update(async () => {
        await this.request('/api/library/' + encodeURIComponent(id), 'DELETE');
        await this.loadLibrary();
        await this.loadBeats();
        this.toast('Clip deleted', 'info');
      });
    },

    async retryDownload(id) {
      await this.update(async () => {
        await this.request('/api/download/retry/' + encodeURIComponent(id), 'POST');
        await this.loadLibrary();
        await this.loadBeats();
      });
    },

    openDetails(clip, opener = document.activeElement) {
      if (!clip) return;
      this.clipDetailsOpener = opener;
      this.clipDetails = { ...clip, tags: clip.tags || '', notes: clip.notes || '' };
      this.clipProjectId = '';
      this.$nextTick(() => {
        const dialog = this.$refs.clipDetailsDialog;
        if (dialog && !dialog.open) dialog.showModal();
      });
    },

    closeDetails() {
      const opener = this.clipDetailsOpener;
      this.$refs.clipDetailsDialog?.close();
      this.clipDetails = null;
      this.clipDetailsOpener = null;
      this.$nextTick(() => {
        if (opener?.getClientRects().length && !opener.disabled) opener.focus();
        else this.$refs.librarySearch?.focus();
      });
    },

    trapDetailsTab(event) {
      const focusable = [...event.currentTarget.querySelectorAll('button, input, select, textarea, a[href]')]
        .filter(control => !control.disabled && control.tabIndex >= 0 && control.getClientRects().length);
      const first = focusable[0];
      const last = focusable.at(-1);
      if (event.shiftKey ? document.activeElement === first : document.activeElement === last) {
        event.preventDefault();
        (event.shiftKey ? last : first).focus();
      }
    },

    async saveDetails() {
      const { id, tags, notes, reviewed } = this.clipDetails;
      await this.update(async () => {
        await this.request('/api/library/' + encodeURIComponent(id), 'PATCH', { tags, notes, reviewed });
        this.closeDetails();
        await this.loadLibrary();
        await this.loadBeats();
      });
    },

    async changeMembership(clipId, projectId, add) {
      if (!projectId) return;
      await this.update(async () => {
        await this.request(this.projectPath(projectId) + '/clips/' + encodeURIComponent(clipId), add ? 'PUT' : 'DELETE');
        await this.loadLibrary();
        if (this.clipDetails?.id === clipId) {
          this.clipDetails.project_ids = this.library.find(clip => clip.id === clipId).project_ids;
          this.clipProjectId = '';
        }
      });
    },

    async loadProjects() {
      this.projects = await (await this.request('/api/projects')).json();
    },

    async createProject() {
      const name = this.newProjectName.trim();
      if (!name) return;
      await this.update(async () => {
        const project = await (await this.request('/api/projects', 'POST', { name })).json();
        this.newProjectName = '';
        this.showNewProject = false;
        await this.loadProjects();
        this.setActiveProject(project.id);
      });
    },

    async deleteProject(id) {
      if (!window.confirm('Remove this project and its beats? Its clips stay in the library.')) return;
      await this.update(async () => {
        await this.request(this.projectPath(id), 'DELETE');
        if (this.activeProjectFilter === id) this.setActiveProject(null);
        await this.loadProjects();
        await this.loadLibrary();
      });
    },

    projectName(id) {
      if (id === 'unassigned') return 'Unassigned';
      return this.projects.find(project => project.id === id)?.name || '';
    },

    projectPath(id = this.projectId) {
      return '/api/projects/' + encodeURIComponent(id || '');
    },

    async loadBeats() {
      const generation = ++this.beatLoadGeneration;
      const project = this.projectId;
      if (!project) return;
      const response = await this.request(this.projectPath(project) + '/beats');
      const beats = await response.json();
      if (this.projectId !== project || generation !== this.beatLoadGeneration) return;
      this.beats = beats;
      if (!this.activeBeat) this.activeBeatId = beats[0]?.id || '';
    },

    async createBeat() {
      const description = this.newBeatDescription.trim();
      if (!description) return;
      await this.update(async () => {
        const beat = await (await this.request(this.projectPath() + '/beats', 'POST', { description })).json();
        this.newBeatDescription = '';
        this.activeBeatId = beat.id;
        await this.loadBeats();
      });
    },

    async saveBeat() {
      const { id, description } = this.beatDraft;
      await this.update(async () => {
        await this.request(this.projectPath() + '/beats/' + encodeURIComponent(id), 'PUT', { description });
        this.beatDraft = null;
        await this.loadBeats();
      });
    },

    async deleteBeat(id) {
      if (!window.confirm('Remove this script beat? Its clips stay in the library.')) return;
      await this.update(async () => {
        await this.request(this.projectPath() + '/beats/' + encodeURIComponent(id), 'DELETE');
        this.beatDraft = null;
        await this.loadBeats();
      });
    },

    async shortlistClip(clipId) {
      if (!this.activeBeat || this.activeBeat.clips.some(clip => clip.clip_id === clipId)) return;
      await this.update(async () => {
        await this.request(this.beatClipPath(this.activeBeatId, clipId), 'PUT', { selected: false });
        await this.loadBeats();
        await this.loadLibrary();
        this.toast('Added to beat', 'success');
      });
    },

    beatClipPath(beatId, clipId) {
      return this.projectPath() + '/beats/' + encodeURIComponent(beatId) + '/clips/' + encodeURIComponent(clipId);
    },

    async setBeatClip(pick, selected) {
      await this.update(async () => {
        await this.request(this.beatClipPath(pick.beat_id, pick.clip_id), 'PUT', {
          selected, in: pick.in ?? null, out: pick.out ?? null,
        });
        this.rangeDraft = null;
        await this.loadBeats();
      });
    },

    async removeBeatClip(pick) {
      await this.update(async () => {
        await this.request(this.beatClipPath(pick.beat_id, pick.clip_id), 'DELETE');
        this.rangeDraft = null;
        await this.loadBeats();
      });
    },

    async exportProject() {
      const url = this.projectPath() + '/export';
      this.exporting = true;
      try {
        // Let the browser stream the ZIP directly to disk, even for large projects.
        const response = await this.request(url + '?check=1');
        if (response.ok) window.location.assign(url);
      } catch (err) {
        this.toast(err.message, 'error');
      } finally {
        this.exporting = false;
      }
    },

    fmtDur(seconds) {
      if (!seconds) return '';
      const s = Math.round(seconds);
      const m = Math.floor(s / 60);
      const h = Math.floor(m / 60);
      const remainder = String(s % 60).padStart(2, '0');
      return h ? h + ':' + String(m % 60).padStart(2, '0') + ':' + remainder : m + ':' + remainder;
    },

    toast(msg, type = 'info') {
      const id = crypto.randomUUID?.() || String(Math.random());
      this.toasts.push({ id, msg, type });
      setTimeout(() => { this.toasts = this.toasts.filter(toast => toast.id !== id); }, 4000);
    },
  };
}
