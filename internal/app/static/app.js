// The site works without this file. It adds live chat and a check before
// steps that cannot be undone.
document.addEventListener("submit", (e) => {
  const ask = e.target.dataset.confirm;
  if (ask && !confirm(ask)) e.preventDefault();
});

// Going back in history keeps what was typed into the form.
document.querySelector("[data-back]")?.addEventListener("click", (e) => {
  if (history.length > 1) {
    e.preventDefault();
    history.back();
  }
});

const chat = document.querySelector("[data-chat]");
if (chat) {
  const last = () => chat.lastElementChild?.dataset.id ?? 0;
  const toEnd = () => { chat.scrollTop = chat.scrollHeight; };
  toEnd();
  const poll = async () => {
    if (document.hidden) return;
    try {
      const reply = await fetch(`${chat.dataset.chat}?after=${last()}`);
      if (!reply.ok || reply.redirected) return;
      for (const m of await reply.json()) {
        const li = document.createElement("li");
        li.dataset.id = m.id;
        if (m.mine) li.className = "mine";
        const p = document.createElement("p");
        p.textContent = m.body;
        const time = document.createElement("time");
        time.textContent = m.at;
        li.append(p, time);
        chat.append(li);
        toEnd();
      }
    } catch { /* offline: the next poll tries again */ }
  };
  const loop = () => poll().finally(() => setTimeout(loop, 4000));
  setTimeout(loop, 4000);
}
