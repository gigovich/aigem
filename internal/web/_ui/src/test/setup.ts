// Gives the DOM matchers every component test leans on - toBeInTheDocument,
// toHaveAttribute, toHaveTextContent - so assertions describe the rendered
// document rather than settling for toBeDefined().
import '@testing-library/jest-dom/vitest'

// jsdom draws no layout and implements no scrolling, scrollIntoView with it:
// calling it would throw, and the palette reveals the highlighted row through
// it on every arrow step. A no-op keeps the other cases quiet; the case that
// cares about the reveal spies on it instead.
Element.prototype.scrollIntoView = () => {}
