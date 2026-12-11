/* Hatchery Factory Cockpit — SSE Stream & Instrument Motion module (reserved for SAC-430) */
(() => {
  'use strict';
  if (globalThis.HatcheryCockpit && typeof globalThis.HatcheryCockpit.registerStreamModule === 'function') {
    globalThis.HatcheryCockpit.registerStreamModule({ name: 'stream-motion-stub' });
  }
})();
