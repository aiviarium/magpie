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

// Passkeys: the server keeps each ceremony's challenge for this browser;
// the script turns its JSON options into WebAuthn calls and back.
const b64 = {
  decode(s) {
    const bin = atob(s.replace(/-/g, "+").replace(/_/g, "/"));
    return Uint8Array.from(bin, (c) => c.charCodeAt(0)).buffer;
  },
  encode(buf) {
    let bin = "";
    for (const b of new Uint8Array(buf)) bin += String.fromCharCode(b);
    return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  },
};

async function call(path, csrf, body) {
  const res = await fetch(path, {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
    body: JSON.stringify(body),
    credentials: "same-origin",
  });
  let out = {};
  try {
    out = await res.json();
  } catch {
    // A refusal from the CSRF check is a page, not JSON.
  }
  if (!res.ok) throw new Error(out.error || "That did not work. Reload the page and try again.");
  return out;
}

function credentialJSON(cred) {
  const r = cred.response;
  const response = { clientDataJSON: b64.encode(r.clientDataJSON) };
  if (r.attestationObject) {
    response.attestationObject = b64.encode(r.attestationObject);
    if (r.getTransports) response.transports = r.getTransports();
  } else {
    response.authenticatorData = b64.encode(r.authenticatorData);
    response.signature = b64.encode(r.signature);
    if (r.userHandle) response.userHandle = b64.encode(r.userHandle);
  }
  return {
    id: cred.id,
    rawId: b64.encode(cred.rawId),
    type: cred.type,
    authenticatorAttachment: cred.authenticatorAttachment || undefined,
    response,
    clientExtensionResults: cred.getClientExtensionResults(),
  };
}

function passkey(button, box, csrf, run) {
  const error = box.querySelector(".error");
  if (!window.PublicKeyCredential) {
    error.textContent = "This browser has no passkeys.";
    error.hidden = false;
    button.disabled = true;
    return;
  }
  button.addEventListener("click", async () => {
    error.hidden = true;
    button.disabled = true;
    try {
      const out = await run();
      location.assign(out.location);
    } catch (e) {
      error.textContent =
        e.name === "NotAllowedError" ? "The passkey was not used. Try again when you are ready." : e.message;
      error.hidden = false;
      button.disabled = false;
    }
  });
}

document.addEventListener("DOMContentLoaded", () => {
  const signIn = document.getElementById("passkey-signin");
  if (signIn) {
    const { csrf, id, next } = signIn.dataset;
    passkey(signIn.querySelector("button"), signIn, csrf, async () => {
      const opts = await call("/passkey/login/begin", csrf, { id, next });
      const pk = opts.publicKey;
      pk.challenge = b64.decode(pk.challenge);
      for (const c of pk.allowCredentials || []) c.id = b64.decode(c.id);
      const cred = await navigator.credentials.get({ publicKey: pk });
      return call("/passkey/login/finish", csrf, credentialJSON(cred));
    });
  }
  const register = document.getElementById("passkey-register");
  if (register) {
    const form = document.getElementById("invite");
    const csrf = form.dataset.csrf;
    passkey(register, register.closest(".passkey"), csrf, async () => {
      const name = form.elements.name;
      if (name && !name.reportValidity()) throw new Error("Give your name first.");
      const opts = await call("/passkey/register/begin", csrf, {
        token: form.elements.token.value,
        name: name ? name.value : "",
      });
      const pk = opts.publicKey;
      pk.challenge = b64.decode(pk.challenge);
      pk.user.id = b64.decode(pk.user.id);
      for (const c of pk.excludeCredentials || []) c.id = b64.decode(c.id);
      const cred = await navigator.credentials.create({ publicKey: pk });
      return call("/passkey/register/finish", csrf, credentialJSON(cred));
    });
  }
});
