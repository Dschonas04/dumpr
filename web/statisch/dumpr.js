// Rückfragen vor dem Löschen, Lage des laufenden Auftrags, Menüs schließen.
document.addEventListener("submit", (e) => {
  const frage = e.target.dataset.frage;
  if (frage && !confirm(frage)) e.preventDefault();
});
document.addEventListener("click", (e) => {
  for (const d of document.querySelectorAll("details.mehr[open]")) if (!d.contains(e.target)) d.open = false;
});
const lage = document.getElementById("lage");
if (lage) {
  let lief = !lage.hidden;
  const fragen = async () => {
    try {
      const a = await fetch("/api/lage");
      if (!a.ok) return;
      const { text } = await a.json();
      // Fertig: neu laden, außer jemand tippt gerade oder hat ein Menü offen.
      if (lief && !text && !document.querySelector("details[open]")) return location.replace(location.pathname);
      lief = lief || !!text;
      lage.hidden = !text;
      lage.textContent = text;
    } catch { /* Server startet gerade neu */ }
  };
  setInterval(fragen, 2000);
}
