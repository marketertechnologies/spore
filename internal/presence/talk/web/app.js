"use strict";

(function () {
  const $ = (id) => document.getElementById(id);
  const Recognition = window.SpeechRecognition || window.webkitSpeechRecognition;
  const synth = window.speechSynthesis;

  let messages = [];
  let rendered = "";
  // Replies already on screen. null until the first load, so history is
  // never read out on opening the page.
  let seen = null;
  let timer = 0;
  let recognizer = null;
  let sending = false;
  // Speech held back while the microphone is open, so it is not dictated
  // into the draft.
  let unsaid = [];

  function element(tag, className, content) {
    const e = document.createElement(tag);
    if (className) e.className = className;
    e.textContent = content;
    return e;
  }

  async function api(path, body) {
    const options = body
      ? { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) }
      : {};
    const response = await fetch(path, options);
    const data = await response.json().catch(() => ({}));
    if (!response.ok) {
      const error = new Error(data.error || "request failed");
      error.status = response.status;
      throw error;
    }
    return data;
  }

  function showLogin() {
    clearTimeout(timer);
    seen = null;
    $("talk").hidden = true;
    $("login").hidden = false;
  }

  async function start() {
    try {
      await loadProjects();
    } catch (error) {
      if (error.status === 401) return showLogin();
    }
    $("login").hidden = true;
    $("talk").hidden = false;
    poll();
  }

  async function loadProjects() {
    const { projects } = await api("/api/projects");
    const select = $("project");
    const wanted = select.value || localStorage.getItem("project");
    if (projects.join("\n") !== Array.from(select.options, (o) => o.value).join("\n")) {
      select.replaceChildren(...projects.map((name) => new Option(name, name)));
      if (projects.includes(wanted)) select.value = wanted;
      rendered = "";
    }
    updateControls();
    $("connection").textContent = projects.length ? "" : "No coordinator has run on this host yet.";
  }

  async function poll() {
    clearTimeout(timer);
    try {
      await loadProjects();
      messages = (await api("/api/messages")).messages;
      announce();
      render();
    } catch (error) {
      if (error.status === 401) return showLogin();
      $("connection").textContent = "Cannot reach the server: " + error.message;
    }
    clearTimeout(timer);
    timer = setTimeout(poll, 1500);
  }

  function announce() {
    const first = seen === null;
    if (first) seen = new Set();
    for (const message of messages) {
      for (const reply of message.replies) {
        const key = message.id + " " + reply.at;
        if (seen.has(key)) continue;
        seen.add(key);
        if (!first && $("speak").checked) {
          const prefix = message.project === $("project").value ? "" : message.project + ": ";
          say(prefix + reply.text);
        }
      }
    }
  }

  function say(content) {
    if (!synth) return;
    if (recognizer) unsaid.push(content);
    else synth.speak(new SpeechSynthesisUtterance(content));
  }

  // While a send is pending the draft is frozen: typing into it or
  // dictating onto it would be erased, or sent twice.
  function updateControls() {
    $("send").disabled = sending || recognizer !== null || !$("project").value;
    $("ptt").disabled = sending;
    $("text").readOnly = sending;
  }

  function stateLabel(message) {
    const label = {
      waiting: "Waiting in the inbox",
      picked_up: "Picked up from the inbox, not proof that it was read",
      answered: "Answered",
    }[message.state] || message.state;
    if (!message.overdue) return label;
    return label + ". No answer after 2 minutes: the coordinator may be busy, waiting at a menu, " +
      "or no longer reading its inbox until something is typed in its terminal.";
  }

  function render() {
    const project = $("project").value;
    const shown = messages.filter((m) => m.project === project);
    const next = project + JSON.stringify(shown);
    if (next === rendered) return;
    rendered = next;
    $("history").replaceChildren(
      ...shown.map((message) => {
        const item = document.createElement("li");
        item.append(element("p", "", message.text), element("p", "hint", stateLabel(message)));
        for (const reply of message.replies) item.append(element("p", "reply", reply.text));
        return item;
      })
    );
    const last = $("history").lastElementChild;
    if (last) last.scrollIntoView({ block: "nearest" });
  }

  $("login").addEventListener("submit", async (event) => {
    event.preventDefault();
    $("login-error").textContent = "";
    try {
      await api("/api/login", { token: $("token").value });
    } catch (error) {
      $("login-error").textContent = error.message;
      return;
    }
    $("token").value = "";
    start();
  });

  $("compose").addEventListener("submit", async (event) => {
    event.preventDefault();
    const content = $("text").value.trim();
    if (!content || recognizer || sending) return;
    // Phones let a page speak only after it did so during a tap.
    if ($("speak").checked) say("");
    sending = true;
    updateControls();
    $("status").textContent = "Sending";
    try {
      await api("/api/messages", { project: $("project").value, text: content });
      $("text").value = "";
      $("status").textContent = "";
      poll();
    } catch (error) {
      if (error.status === 401) return showLogin();
      $("status").textContent = "Not sent: " + error.message;
    } finally {
      sending = false;
      updateControls();
    }
  });

  $("project").addEventListener("change", () => {
    localStorage.setItem("project", $("project").value);
    render();
  });

  if (synth) {
    $("speak").checked = localStorage.getItem("speak") === "yes";
    $("speak").addEventListener("change", () => {
      localStorage.setItem("speak", $("speak").checked ? "yes" : "no");
      if ($("speak").checked) {
        say("");
      } else {
        unsaid = [];
        synth.cancel();
      }
    });
  } else {
    $("speak-label").hidden = true;
  }

  function startTalking() {
    if (recognizer || sending) return;
    if (synth) synth.cancel();
    const before = $("text").value.trim();
    const current = new Recognition();
    current.continuous = true;
    current.interimResults = true;
    current.lang = navigator.language;
    current.onresult = (event) => {
      let heard = "";
      for (let i = 0; i < event.results.length; i++) heard += event.results[i][0].transcript;
      $("text").value = [before, heard.trim()].filter(Boolean).join(" ");
    };
    current.onerror = (event) => {
      $("status").textContent = "Speech recognition: " + event.error + ". You can type instead.";
    };
    current.onend = () => {
      recognizer = null;
      $("ptt").classList.remove("live");
      updateControls();
      unsaid.splice(0).forEach(say);
    };
    try {
      current.start();
    } catch (error) {
      $("status").textContent = "Speech recognition: " + error.message;
      return;
    }
    recognizer = current;
    $("status").textContent = "";
    $("ptt").classList.add("live");
    updateControls();
  }

  function stopTalking() {
    if (recognizer) recognizer.stop();
  }

  if (Recognition) {
    const button = $("ptt");
    button.hidden = false;
    $("heard").hidden = false;
    $("heard").textContent = "Your browser may send the audio to its vendor to recognize it.";
    button.addEventListener("pointerdown", (event) => {
      event.preventDefault();
      button.setPointerCapture(event.pointerId);
      startTalking();
    });
    for (const name of ["pointerup", "pointercancel", "lostpointercapture", "blur"]) {
      button.addEventListener(name, stopTalking);
    }
    button.addEventListener("contextmenu", (event) => event.preventDefault());
    button.addEventListener("keydown", (event) => {
      if (event.key !== " " && event.key !== "Enter") return;
      event.preventDefault();
      if (!event.repeat) startTalking();
    });
    button.addEventListener("keyup", (event) => {
      if (event.key === " " || event.key === "Enter") stopTalking();
    });
  } else {
    $("heard").hidden = false;
    $("heard").textContent = "No speech recognition in this browser: type, or use the keyboard's dictation.";
  }

  start();
})();
