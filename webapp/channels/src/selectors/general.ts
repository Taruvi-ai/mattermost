// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

import {getAccessControlSettings} from 'mattermost-redux/selectors/entities/access_control';
import {getConfig, getLicense} from 'mattermost-redux/selectors/entities/general';

import type {GlobalState} from 'types/store';

declare global {
    interface Window {
        basename: string;
    }
}

export function getBasePath(state: GlobalState) {
    const config = getConfig(state) || {};

    if (config.SiteURL) {
        return new URL(config.SiteURL).pathname;
    }

    return window.basename || '/';
}

export function getConnectionId(state: GlobalState) {
    return state.websocket.connectionId;
}

export function isOpenIDOnly(state: GlobalState) {
    const config = getConfig(state);
    const licensed = getLicense(state)?.IsLicensed === 'true';

    return config.EnableSignUpWithOpenId === 'true' &&
        config.EnableSignInWithEmail !== 'true' && config.EnableSignInWithUsername !== 'true' &&
        config.EnableSignUpWithGitLab !== 'true' && config.EnableSignUpWithGoogle !== 'true' &&
        config.EnableSignUpWithOffice365 !== 'true' &&
        !(licensed && (config.EnableLdap === 'true' || config.EnableSaml === 'true'));
}

export function isDevModeEnabled(state: GlobalState) {
    const config = getConfig(state);
    const EnableDeveloper = config && config.EnableDeveloper ? config.EnableDeveloper === 'true' : false;
    return EnableDeveloper;
}

export function isChannelAccessControlEnabled(state: GlobalState): boolean {
    const accessControlSettings = getAccessControlSettings(state);

    // Channel-level access control requires main ABAC toggle
    // Permission system (MANAGE_CHANNEL_ACCESS_RULES) handles granular access
    return accessControlSettings.EnableAttributeBasedAccessControl;
}
