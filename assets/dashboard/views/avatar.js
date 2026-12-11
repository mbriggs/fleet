import { $, state, enc, showToast } from '../state.js';
import { api } from '../api.js';
import { scheduleRefresh } from '../app.js';
import { agentGlyph } from './roster.js';

const dialog = $('avatarDialog');
const canvas = $('avatarCrop');
const zoom = $('avatarZoom');
const file = $('avatarFile');
const size = canvas.width;
let agent;
let image;
let x, y;
let saving = false;
let selection = 0;

function clearImage() {
  selection++;
  image?.close();
  image = null;
  file.value = '';
  canvas.hidden = true;
  $('cropTools').hidden = true;
  $('avatarCurrent').hidden = false;
  $('avatarError').textContent = '';
}

export function openAvatarEditor() {
  agent = state.detail?.agent;
  if (!agent || saving) return;
  clearImage();
  $('avatarTitle').textContent = `Image for ${agent.name}`;
  $('avatarCurrent').innerHTML = agentGlyph(agent.name, agent.avatar_version ?? null);
  $('avatarReset').hidden = !agent.avatar_version;
  $('avatarSave').disabled = true;
  dialog.showModal();
}

$('agentPlate').addEventListener('click', openAvatarEditor);
$('avatarCancel').addEventListener('click', () => dialog.close());
dialog.addEventListener('close', clearImage);
dialog.addEventListener('cancel', (event) => { if (saving) event.preventDefault(); });
$('avatarReset').addEventListener('click', () => {
  clearImage();
  $('avatarCurrent').innerHTML = agentGlyph(agent.name, null);
  $('avatarSave').disabled = false;
  $('avatarReset').hidden = true;
});

// Keep the crop center in source coordinates so zooming preserves the subject.
function cropSide() {
  return Math.min(image.width, image.height) / zoom.valueAsNumber;
}

function draw(dx = 0, dy = 0) {
  if (!image) return;
  const side = cropSide();
  const half = side / 2;
  x = Math.max(half, Math.min(image.width - half, x - dx * side / size));
  y = Math.max(half, Math.min(image.height - half, y - dy * side / size));
  const ctx = canvas.getContext('2d');
  ctx.clearRect(0, 0, size, size);
  ctx.imageSmoothingQuality = 'high';
  ctx.drawImage(image, x - half, y - half, side, side, 0, 0, size, size);
}

$('avatarChoose').addEventListener('click', () => file.click());
file.addEventListener('change', async () => {
  const selected = file.files[0];
  if (!selected) return;
  file.value = '';
  const token = ++selection;
  const error = $('avatarError');
  error.textContent = '';
  if (!['image/png', 'image/jpeg', 'image/webp', 'image/gif'].includes(selected.type)) {
    error.textContent = 'Choose a PNG, JPEG, WebP or GIF.';
    return;
  }
  if (selected.size > 10 * 1024 * 1024) {
    error.textContent = 'Choose an image smaller than 10 MB.';
    return;
  }
  try {
    const bitmap = await createImageBitmap(selected);
    if (token !== selection) { bitmap.close(); return; }
    image?.close();
    image = bitmap;
    x = image.width / 2;
    y = image.height / 2;
    zoom.value = '1';
    draw();
    $('avatarCurrent').hidden = true;
    canvas.hidden = false;
    $('cropTools').hidden = false;
    $('avatarReset').hidden = !agent.avatar_version;
    $('avatarSave').disabled = false;
    canvas.focus();
  } catch {
    if (token === selection) error.textContent = 'Cannot read this image. Try another file.';
  }
});

zoom.addEventListener('input', () => draw());
let lastX, lastY;
canvas.addEventListener('pointerdown', (event) => {
  if (!event.isPrimary) return;
  canvas.setPointerCapture(event.pointerId);
  lastX = event.clientX;
  lastY = event.clientY;
});
canvas.addEventListener('pointermove', (event) => {
  if (!canvas.hasPointerCapture(event.pointerId)) return;
  draw(event.clientX - lastX, event.clientY - lastY);
  lastX = event.clientX;
  lastY = event.clientY;
});
canvas.addEventListener('keydown', (event) => {
  const delta = { ArrowUp: [0, -4], ArrowDown: [0, 4], ArrowLeft: [-4, 0], ArrowRight: [4, 0] }[event.key];
  if (!delta) return;
  event.preventDefault();
  draw(...delta);
});

$('avatarSave').addEventListener('click', async () => {
  const name = agent.name;
  const pixels = image && canvas.getContext('2d').getImageData(0, 0, size, size).data;
  saving = true;
  selection++;
  for (const button of dialog.querySelectorAll('button, input')) button.disabled = true;
  try {
    await api(`/api/agents/${enc(name)}/avatar`, pixels ? { method: 'PUT', body: pixels } : { method: 'DELETE' });
    dialog.close();
    scheduleRefresh(0);
    showToast(`Updated image for ${name}`);
  } catch (err) {
    $('avatarError').textContent = err.message;
  } finally {
    saving = false;
    for (const button of dialog.querySelectorAll('button, input')) button.disabled = false;
  }
});
