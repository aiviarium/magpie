// The invite page: post the token from the link's fragment, which never
// reaches the server otherwise, and drop it from the address bar.
document.addEventListener("DOMContentLoaded", () => {
  const form = document.getElementById("invite-open");
  if (!form) return;
  const token = location.hash.slice(1);
  history.replaceState(null, "", location.pathname);
  if (!token) {
    form.querySelector(".note").textContent = "This link has no invite in it. Open the whole link you were sent.";
    return;
  }
  form.elements.token.value = token;
  form.submit();
});
