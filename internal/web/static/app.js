// RepoHerder's only JavaScript. It refreshes the repository list in place and
// applies sort/search/view changes without reloading the page. Every control
// still works with JavaScript disabled.
(() => {
  // Backup folder names follow the browser's clock. The server falls back to
  // its own timezone when this cookie is missing.
  try {
    const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
    if (zone) {
      document.cookie =
        "repoherder_tz=" + encodeURIComponent(zone) +
        "; path=/; max-age=31536000; samesite=lax";
    }
  } catch (_) {
    // The server fallback is enough.
  }

  const list = document.getElementById("repo-list");
  const count = document.getElementById("repo-count");
  if (!list || !count) {
    return;
  }

  const sortForm = document.querySelector(".sort-form");
  const sortSelect = document.getElementById("sort");
  const searchInput = document.getElementById("repo-search");
  const refreshLink = document.getElementById("refresh-repos");
  const viewLinks = Array.from(document.querySelectorAll(".view-toggle a"));
  const customCheck = document.getElementById("custom-dir");
  const customFields = document.getElementById("custom-dir-fields");
  const rootSelect = document.getElementById("repo-root");
  const subdirInput = document.getElementById("repo-subdir");
  const folderList = document.getElementById("folder-list");
  const statsPanel = document.getElementById("dashboard-stats");
  const healthPanel = document.getElementById("herd-health");
  const recentPanel = document.getElementById("recent-updated");
  const summaryText = document.getElementById("dashboard-summary");
  const sideCount = document.getElementById("side-repo-count");
  const topCount = document.getElementById("topbar-repo-count");

  let timer = null;
  let folderRequest = 0;
  let searchTimer = null;
  let requestID = 0;
  let lastHTML = list.innerHTML;
  let currentSort = list.dataset.sort || "category";
  let currentView = list.dataset.view || "comfortable";
  let currentQuery = list.dataset.query || "";

  function localizeTimes(root) {
    if (!root) {
      return;
    }
    for (const element of root.querySelectorAll("time[datetime]")) {
      const value = element.getAttribute("datetime");
      const date = new Date(value);
      if (Number.isNaN(date.getTime())) {
        continue;
      }
      const pad = (value) => String(value).padStart(2, "0");
      const months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
      const hours = date.getHours();
      const displayHour = hours % 12 || 12;
      const suffix = hours >= 12 ? "PM" : "AM";
      element.textContent =
        `${months[date.getMonth()]} ${date.getDate()}, ` +
        `${displayHour}:${pad(date.getMinutes())} ${suffix}`;
    }
  }

  async function loadFolders() {
    if (!rootSelect || !folderList || !customCheck || !customCheck.checked) {
      return;
    }

    const id = ++folderRequest;
    try {
      const response = await fetch(
        "/api/folders?root=" + encodeURIComponent(rootSelect.value),
        { headers: { Accept: "application/json" }, cache: "no-store" },
      );
      if (!response.ok) {
        return;
      }
      const data = await response.json();
      if (id !== folderRequest) {
        return;
      }
      folderList.replaceChildren();
      for (const folder of data.folders || []) {
        const option = document.createElement("option");
        option.value = folder;
        folderList.appendChild(option);
      }
    } catch (_) {
      // Suggestions are optional; typing a path still works.
    }
  }

  function toggleCustomFields() {
    if (!customCheck || !customFields) {
      return;
    }
    customFields.hidden = !customCheck.checked;
    if (customCheck.checked) {
      loadFolders();
    }
  }

  function updateURL(sort, view, query) {
    const url = new URL(window.location.href);
    url.searchParams.set("sort", sort);
    url.searchParams.set("view", view);
    if (query) {
      url.searchParams.set("q", query);
    } else {
      url.searchParams.delete("q");
    }
    window.history.replaceState(null, "", url.pathname + url.search);
  }

  function updateControls(sort, view, query) {
    if (sortSelect) {
      sortSelect.value = sort;
    }
    if (searchInput) {
      searchInput.value = query;
    }
    for (const link of viewLinks) {
      const active = link.dataset.view === view;
      link.classList.toggle("button-primary", active);
      const url = new URL(link.href, window.location.origin);
      url.searchParams.set("sort", sort);
      url.searchParams.set("view", link.dataset.view);
      if (query) {
        url.searchParams.set("q", query);
      } else {
        url.searchParams.delete("q");
      }
      link.href = url.pathname + url.search;
    }
    list.dataset.sort = sort;
    list.dataset.view = view;
    list.dataset.query = query;
  }

  async function load(sort, view, query, updateControlsAndURL) {
    if (document.hidden) {
      return;
    }

    const id = ++requestID;
    try {
      const url = new URL("/api/repos", window.location.origin);
      url.searchParams.set("sort", sort);
      url.searchParams.set("view", view);
      if (query) {
        url.searchParams.set("q", query);
      }

      const response = await fetch(url, {
        headers: { Accept: "application/json" },
        cache: "no-store",
      });

      if (response.status === 401) {
        window.location.href = "/login";
        return;
      }
      if (!response.ok) {
        return;
      }

      const data = await response.json();
      if (id !== requestID) {
        return;
      }

      currentSort = sort;
      currentView = view;
      currentQuery = query;
      count.textContent = data.count;
      if (data.html !== lastHTML) {
        list.innerHTML = data.html;
        localizeTimes(list);
        lastHTML = data.html;
      }
      if (statsPanel && typeof data.stats_html === "string") {
        statsPanel.innerHTML = data.stats_html;
      }
      if (healthPanel && typeof data.health_html === "string") {
        healthPanel.innerHTML = data.health_html;
      }
      if (recentPanel && typeof data.recent_html === "string") {
        recentPanel.innerHTML = data.recent_html;
        localizeTimes(recentPanel);
      }
      if (summaryText && typeof data.summary === "string") {
        summaryText.textContent = data.summary;
      }
      if (sideCount && typeof data.repo_total === "number") {
        sideCount.textContent = data.repo_total;
      }
      if (topCount && typeof data.repo_total === "number") {
        topCount.textContent = data.repo_total + " repositories";
      }
      if (updateControlsAndURL) {
        updateControls(sort, view, query);
        updateURL(sort, view, query);
      }
    } catch (_) {
      // A temporary network error is not worth interrupting the page.
    }
  }


  function start() {
    if (!timer) {
      timer = window.setInterval(() => {
        if (searchInput && document.activeElement === searchInput) {
          return;
        }
        load(currentSort, currentView, currentQuery, false);
      }, 5000);
    }
  }

  function stop() {
    if (timer) {
      window.clearInterval(timer);
      timer = null;
    }
  }

  if (sortForm) {
    sortForm.addEventListener("submit", (event) => {
      event.preventDefault();
      const sort = sortSelect ? sortSelect.value : currentSort;
      const query = searchInput ? searchInput.value : currentQuery;
      load(sort, currentView, query, true);
    });
  }

  if (searchInput) {
    searchInput.addEventListener("input", () => {
      window.clearTimeout(searchTimer);
      searchTimer = window.setTimeout(() => {
        load(currentSort, currentView, searchInput.value, true);
      }, 300);
    });
  }

  if (refreshLink) {
    refreshLink.addEventListener("click", (event) => {
      event.preventDefault();
      const query = searchInput ? searchInput.value : currentQuery;
      load(currentSort, currentView, query, true);
    });
  }

  for (const link of viewLinks) {
    link.addEventListener("click", (event) => {
      event.preventDefault();
      const sort = sortSelect ? sortSelect.value : currentSort;
      const query = searchInput ? searchInput.value : currentQuery;
      load(sort, link.dataset.view, query, true);
    });
  }

  document.addEventListener("visibilitychange", () => {
    if (document.hidden) {
      stop();
    } else {
      load(currentSort, currentView, currentQuery, false);
      start();
    }
  });

  if (customCheck) {
    toggleCustomFields();
    customCheck.addEventListener("change", toggleCustomFields);
  }
  if (rootSelect) {
    rootSelect.addEventListener("change", () => {
      if (subdirInput) {
        subdirInput.value = "";
      }
      loadFolders();
    });
  }

  const branchList = document.getElementById("branch-list");
  const selectAllBranches = document.getElementById("select-all-branches");
  if (branchList && selectAllBranches) {
    const branchBoxes = () =>
      Array.from(branchList.querySelectorAll('input[name="branch"]:not(:disabled)'));
    const syncSelectAll = () => {
      const boxes = branchBoxes();
      const allChecked = boxes.length > 0 && boxes.every((box) => box.checked);
      selectAllBranches.hidden = boxes.length === 0;
      selectAllBranches.textContent = allChecked ? "Clear all" : "Select all";
    };
    selectAllBranches.addEventListener("click", (event) => {
      event.preventDefault();
      const boxes = branchBoxes();
      const check = boxes.some((box) => !box.checked);
      for (const box of boxes) {
        box.checked = check;
      }
      syncSelectAll();
    });
    branchList.addEventListener("change", syncSelectAll);
    syncSelectAll();
  }

  localizeTimes(document);

  if (!document.hidden) {
    start();
  }
})();
