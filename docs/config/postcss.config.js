const fs = require('fs');
const autoprefixer = require('autoprefixer');
const purgecss = require('@fullhuman/postcss-purgecss');
const postcssScss = require('postcss-scss');
const selectorParser = require('postcss-selector-parser');

function whitelister(filePaths) {
  const selectors = new Set();
  const parser = selectorParser((root) => {
    root.walk((node) => {
      if (node.type === 'class' || node.type === 'id' || node.type === 'tag') {
        if (node.value) selectors.add(node.value);
      } else if (node.type === 'attribute') {
        if (node.attribute) selectors.add(node.attribute);
      }
    });
  });
  for (const filePath of filePaths) {
    const root = postcssScss.parse(fs.readFileSync(filePath, 'utf-8'));
    root.walkRules((rule) => {
      try {
        parser.processSync(rule.selector);
      } catch (_) {}
    });
  }
  return [...selectors].sort();
}

module.exports = {
  plugins: [
    autoprefixer(),
    purgecss({
      content: [
        './node_modules/@hyas/doks/layouts/**/*.html',
        './node_modules/@hyas/doks/content/**/*.md',
        './layouts/**/*.html',
        './content/**/*.md',
      ],
      safelist: [
        'lazyloaded',
        'table',
        'thead',
        'tbody',
        'tr',
        'th',
        'td',
        'h5',
        'alert-link',
        'container-xxl',
        'container-fluid',
        ...whitelister([
          './node_modules/@hyas/doks/assets/scss/common/_variables.scss',
          './node_modules/@hyas/doks/assets/scss/components/_alerts.scss',
          './node_modules/@hyas/doks/assets/scss/components/_buttons.scss',
          './node_modules/@hyas/doks/assets/scss/components/_code.scss',
          './node_modules/@hyas/doks/assets/scss/components/_syntax.scss',
          './node_modules/@hyas/doks/assets/scss/components/_search.scss',
          './node_modules/@hyas/doks/assets/scss/common/_dark.scss',
          './node_modules/katex/dist/katex.css',
        ]),
      ],
    }),
  ],
}
