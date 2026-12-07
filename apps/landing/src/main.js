import "./style.css";

document.getElementById("year").textContent = new Date().getFullYear();

// Fade sections in as they scroll into view.
const io = new IntersectionObserver((entries) => {
  for (const e of entries) if (e.isIntersecting) e.target.classList.add("in");
}, { threshold: 0.15 });
document.querySelectorAll("section").forEach((s) => io.observe(s));
