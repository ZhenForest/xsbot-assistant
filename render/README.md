# 图片回复的离线资源

前端库取自下列 npm 发布包。运行时无需 Node.js 或联网下载。保留原始内容，仅调整文件名和目录。KaTeX 使用 Chrome 支持的 WOFF2 字体，另附 [KaTeX 字体许可证](licenses/katex-fonts.txt)。

- [markdown-it 15.1.0](https://registry.npmjs.org/markdown-it/-/markdown-it-15.1.0.tgz) · [许可证](licenses/markdown-it.txt)
  - dist/browser/markdown-it.umd.min.js → markdown-it.js
  - `sha512-E6taz2PK9J4gjjLUWLEbUO3l6wnlxUMY4rD221N9SQgusthhVyumVewMFdH+qSnIvD6y4Gq5pcEpIhUCeVnsCQ==`

- [@vscode/markdown-it-katex 1.1.2](https://registry.npmjs.org/@vscode/markdown-it-katex/-/markdown-it-katex-1.1.2.tgz) · [许可证](licenses/markdown-it-katex.txt)
  - dist/index.js → markdown-it-katex.js
  - `sha512-+4IIv5PgrmhKvW/3LpkpkGg257OViEhXkOOgCyj5KMsjsOfnRXkni8XAuuF9Ui5p3B8WnUovlDXAQNb8RJ/RaQ==`

- [katex 0.16.27](https://registry.npmjs.org/katex/-/katex-0.16.27.tgz) · [许可证](licenses/katex.txt)
  - dist/katex.min.js、dist/katex.min.css → katex.js、katex.css，dist/fonts/*.woff2 → fonts/
  - `sha512-aeQoDkuRWSqQN6nSvVCEFvfXdqo1OQiCmmW1kc9xSdjutPv7BGO7pqY9sQRJpMOGrEdfDgF2TfRXe5eUAD2Waw==`

- [@highlightjs/cdn-assets 11.13.0](https://registry.npmjs.org/@highlightjs/cdn-assets/-/cdn-assets-11.13.0.tgz) · [许可证](licenses/cdn-assets.txt)
  - highlight.min.js、styles/github.min.css → highlight.js、highlight.css
  - `sha512-MLjGCvvXhQmBPuCFA0UWl7FGwL8mAsHASG6XJ2PdEq2ZGy/bVwEZRejnUIWzvfbtxUFR0ULNYU0jaw6pHjYJPg==`
