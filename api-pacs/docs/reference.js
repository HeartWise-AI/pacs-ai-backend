// Stoplight's desktop sidebar reserves 300px even on a phone.
const compact = window.matchMedia('(max-width: 800px)');
const reference = document.querySelector('elements-api');
function updateLayout() {
  reference.setAttribute('layout', compact.matches ? 'stacked' : 'sidebar');
}
updateLayout();
compact.addEventListener('change', updateLayout);
