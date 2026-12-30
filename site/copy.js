const button = document.querySelector('.bar button');
if (navigator.clipboard && button) {
  button.hidden = false;
  button.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(document.getElementById('commands').textContent);
      button.textContent = 'Copied';
    } catch {
      button.textContent = 'Select text below';
    }
    setTimeout(() => { button.textContent = 'Copy commands'; }, 2500);
  });
}
