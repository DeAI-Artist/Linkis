@echo off
title Linkis API
cd /d "%~dp0"
where node >nul 2>&1 || (echo Install Node.js first: https://nodejs.org& pause & exit /b 1)
if not exist node_modules\ethers call npm install --omit=dev --no-audit --no-fund || (pause & exit /b 1)
node linkis-api.mjs
if errorlevel 1 pause
