// Only the fixed template executes. Model content enters as Markdown data.
window.xsbotReady = (async () => {
  const md = markdownit({
    html: false,
    highlight: (text, lang) => hljs.getLanguage(lang)
      ? hljs.highlight(text, { language: lang }).value : ''
  }).use(exports.default, {
    trust: false, throwOnError: true, maxExpand: 500, maxSize: 10
  })
  md.renderer.rules.image = () => '[图片]'
  const main = document.querySelector('main')
  main.innerHTML = md.render(JSON.parse(document.querySelector('#answer').textContent))
  if (!main.textContent.trim() || main.querySelector('.katex-error')) return false
  main.getBoundingClientRect()
  await document.fonts.ready
  for (const formula of main.querySelectorAll('.katex-display')) {
    if (formula.scrollWidth > formula.clientWidth) {
      formula.style.fontSize = (0.98 * formula.clientWidth / formula.scrollWidth) + 'em'
    }
  }
  return true
})()
