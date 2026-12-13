try {
  const mode = localStorage.getItem('dsh-theme');
  document.documentElement.dataset.theme = (mode === 'dark' || mode === 'light') ? mode : (matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
} catch { /* storage may be disabled */ }
